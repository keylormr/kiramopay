// Package ledger implements the double-entry journal write path.
//
// Every monetary movement in KiramoPay is expressed as a Posting with >= 2
// Entries whose debits and credits balance per currency. Postings are
// written inside a SERIALIZABLE transaction with bounded retries on
// SQLSTATE 40001 (serialization_failure) or 40P01 (deadlock_detected).
//
// The cached wallets.balance_* columns are updated *inside the same tx*
// alongside the journal entries — never one without the other.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Side identifies which side of a double-entry posting an Entry belongs to.
type Side string

const (
	Debit  Side = "debit"
	Credit Side = "credit"
)

// SystemAccountCode references one of the system accounts seeded by 020.
type SystemAccountCode string

const (
	SystemFeesCRC     SystemAccountCode = "SYSTEM:FEES:CRC"
	SystemFeesUSD     SystemAccountCode = "SYSTEM:FEES:USD"
	SystemSuspenseCRC SystemAccountCode = "SYSTEM:SUSPENSE:CRC"
	SystemSuspenseUSD SystemAccountCode = "SYSTEM:SUSPENSE:USD"
	SystemExternalCRC SystemAccountCode = "SYSTEM:EXTERNAL:CRC"
	SystemExternalUSD SystemAccountCode = "SYSTEM:EXTERNAL:USD"
	SystemReserveCRC  SystemAccountCode = "SYSTEM:RESERVE:CRC"
	SystemReserveUSD  SystemAccountCode = "SYSTEM:RESERVE:USD"
	SystemEscrowCRC   SystemAccountCode = "SYSTEM:ESCROW:CRC"
	SystemEscrowUSD   SystemAccountCode = "SYSTEM:ESCROW:USD"
	SystemSavingsCRC  SystemAccountCode = "SYSTEM:SAVINGS:CRC"
	SystemSavingsUSD  SystemAccountCode = "SYSTEM:SAVINGS:USD"
	// SystemPromotionsCRC es el fondo de promociones (migracion 066): la
	// empresa lo fondea con plata propia (capital) y los canjes de cashback
	// salen de ahi.
	SystemPromotionsCRC SystemAccountCode = "SYSTEM:PROMOTIONS:CRC"
	// SystemCapitalCRC y SystemCapitalUSD son el capital propio de KiramoPay
	// (migracion 087): el efectivo de la empresa que NO es de los usuarios. La
	// reserva es exactamente igual a lo que se les debe a ellos; todo lo demas
	// vive aqui. Ver ReservaACapital y CapitalAReserva.
	SystemCapitalCRC SystemAccountCode = "SYSTEM:CAPITAL:CRC"
	SystemCapitalUSD SystemAccountCode = "SYSTEM:CAPITAL:USD"
)

// ReserveFor devuelve la cuenta de reserva de la moneda.
func ReserveFor(currency string) SystemAccountCode {
	if currency == "USD" {
		return SystemReserveUSD
	}
	return SystemReserveCRC
}

// CapitalFor devuelve la cuenta de capital propio de la moneda.
func CapitalFor(currency string) SystemAccountCode {
	if currency == "USD" {
		return SystemCapitalUSD
	}
	return SystemCapitalCRC
}

// ReservaACapital devuelve las dos patas que pasan `amount` de la reserva al
// capital propio: debito capital, credito reserva. La reserva baja y el capital
// sube lo mismo.
//
// Se agrega a un asiento cuando el pasivo con los usuarios BAJO por algo que no
// sale del sistema —una comision cobrada, una compra de cripto—: la plata sigue
// siendo de KiramoPay, pero ya no respalda a nadie. Las dos patas balancean
// solas, asi que no alteran el equilibrio del asiento que las lleva.
func ReservaACapital(currency string, amount int64) []Entry {
	return []Entry{
		{Account: Account{SystemCode: CapitalFor(currency)}, Side: Debit, AmountMinor: amount, Currency: currency},
		{Account: Account{SystemCode: ReserveFor(currency)}, Side: Credit, AmountMinor: amount, Currency: currency},
	}
}

// CapitalAReserva devuelve las dos patas que pasan `amount` del capital propio
// a la reserva: debito reserva, credito capital. Es el reves de ReservaACapital:
// se agrega cuando el pasivo con los usuarios SUBIO por algo que la empresa
// pone de su bolsillo —un cashback, una venta de cripto—.
func CapitalAReserva(currency string, amount int64) []Entry {
	return []Entry{
		{Account: Account{SystemCode: ReserveFor(currency)}, Side: Debit, AmountMinor: amount, Currency: currency},
		{Account: Account{SystemCode: CapitalFor(currency)}, Side: Credit, AmountMinor: amount, Currency: currency},
	}
}

// Account is a polymorphic reference to a user wallet, a merchant wallet or a
// system account. Exactly one of UserID/MerchantID/SystemCode must be set.
type Account struct {
	UserID string
	// MerchantID addresses a shop's own balance. Business income lands here
	// instead of the owner's personal wallet; the owner withdraws explicitly.
	MerchantID string
	SystemCode SystemAccountCode
}

// Entry is one leg of a posting.
type Entry struct {
	Account     Account
	Side        Side
	AmountMinor int64
	Currency    string // ISO-like code, e.g. CRC, USD
}

// Posting is one atomic monetary event. Entries must balance per currency.
type Posting struct {
	Description    string
	Metadata       map[string]any
	IdempotencyKey string // optional; UNIQUE-enforced at DB level
	TxID           string // optional FK to transactions.id
	CreatedBy      string // user_id originating the request
	Entries        []Entry

	// EnLaMismaTx corre DENTRO de la transaccion del asiento, justo antes del
	// COMMIT, con todas las invariantes del libro ya establecidas.
	//
	// Existe porque los modulos que mueven dinero guardan ademas una fila
	// propia — el objetivo de ahorro, el escrow, el pedido — y hacerlo DESPUES
	// de Post deja una ventana en la que el dinero ya se movio y la fila no lo
	// refleja. Ninguna compensacion cierra esa ventana del todo: la
	// compensacion tambien puede fallar.
	//
	// Reglas para quien la use:
	//   - Solo escribir por el `tx` que se recibe. Usar el pool por fuera queda
	//     fuera de la transaccion y reabre el agujero que esto viene a cerrar.
	//   - Ningun efecto irreversible (correos, cobros a terceros, notificaciones):
	//     un reintento por conflicto de serializacion la ejecuta otra vez, y un
	//     fallo posterior revierte la transaccion pero no lo que se mando afuera.
	//   - Devolver error aborta el asiento entero. Es el punto: si la fila del
	//     modulo no se puede escribir, el dinero no se mueve.
	EnLaMismaTx func(ctx context.Context, tx pgx.Tx) error

	// EmisionDeRevision marca la unica entrada de dinero de prueba a las cuentas
	// de revision (ver revision.go). Solo la usa internal/revision.
	EmisionDeRevision bool
}

// Engine writes Postings atomically. It also maintains the wallets balance
// cache for user accounts.
type Engine struct {
	pool        *pgxpool.Pool
	maxAttempts int
	logger      *slog.Logger
}

// NewEngine wires the engine. maxAttempts defaults to 8 — enough headroom for
// bursts of contending serializable transactions on the same wallet.
func NewEngine(pool *pgxpool.Pool, logger *slog.Logger) *Engine {
	return &Engine{pool: pool, maxAttempts: 8, logger: logger}
}

// Post writes the posting + entries + updates balance cache inside a
// SERIALIZABLE transaction with retries on serialization conflicts.
//
// Returns the posting_id on success; ErrIdempotent if a posting with the
// same idempotency key already exists (and the existing posting_id).
func (e *Engine) Post(ctx context.Context, p *Posting) (string, error) {
	if err := validatePosting(p); err != nil {
		return "", err
	}

	var (
		lastErr   error
		postingID string
	)
	for attempt := 1; attempt <= e.maxAttempts; attempt++ {
		postingID, lastErr = e.postOnce(ctx, p)
		if lastErr == nil {
			return postingID, nil
		}
		if errors.Is(lastErr, ErrIdempotent) {
			return postingID, lastErr
		}
		if !isRetryable(lastErr) && !errors.Is(lastErr, errIdempotencyRace) {
			return "", lastErr
		}
		// Exponential backoff with FULL jitter (base + rand[0,base]) so that a
		// herd of conflicting txs doesn't retry in lockstep and re-collide.
		base := time.Duration(attempt*attempt) * 3 * time.Millisecond
		backoff := base + time.Duration(rand.Int63n(int64(base)+1))
		if e.logger != nil {
			e.logger.Warn("ledger.post retrying",
				"attempt", attempt, "err", lastErr.Error(), "backoff", backoff.String())
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(backoff):
		}
	}
	return "", fmt.Errorf("ledger.post exhausted retries: %w", lastErr)
}

// MerchantBalance returns a shop's balance in minor units for one currency,
// derived straight from the journal (credits minus debits on its account).
//
// Deliberately not cached: the `wallets` table caches user balances and is
// reconciled against the journal, so a second cache would be a second thing
// that can drift. A shop's entry count is small enough to sum on read.
func (e *Engine) MerchantBalance(ctx context.Context, merchantID, currency string) (int64, error) {
	var bal int64
	err := e.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(CASE WHEN je.direction = 'credit' THEN je.amount_minor
		                          ELSE -je.amount_minor END), 0)
		   FROM journal_entries je
		   JOIN ledger_accounts la ON la.id = je.account_id
		  WHERE la.merchant_id = $1::uuid
		    AND la.currency = $2
		    AND la.type = 'merchant_wallet'`,
		merchantID, currency,
	).Scan(&bal)
	if err != nil {
		return 0, fmt.Errorf("merchant balance: %w", err)
	}
	return bal, nil
}

// PostingExists reports whether a posting with the given idempotency key has
// already been recorded. It lets a caller make a non-idempotent side effect
// (e.g. a state update paired with a posting) safe against retries by checking
// before acting. An empty key is never considered to exist.
func (e *Engine) PostingExists(ctx context.Context, idempotencyKey string) (bool, error) {
	if idempotencyKey == "" {
		return false, nil
	}
	var exists bool
	if err := e.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM journal_postings WHERE idempotency_key = $1)`,
		idempotencyKey).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

// PostingTxID devuelve el tx_id del asiento guardado bajo esta llave de
// idempotencia, y si existe alguno.
//
// Existe para que quien recibe ErrIdempotent pueda comprobar que el asiento que
// ya esta escrito es el de SU movimiento antes de darlo por bueno. La llave de
// `transactions` incluye la fecha y la del libro no, asi que en principio una
// misma llave puede quedar apuntando a un asiento de otro movimiento: darlo por
// hecho seria afirmar que se movio un dinero que no se movio.
//
// Devuelve ok=false cuando no hay asiento con esa llave. El tx_id puede venir
// vacio: es una columna opcional y hay asientos que no cuelgan de ninguna fila
// de `transactions`.
func (e *Engine) PostingTxID(ctx context.Context, idempotencyKey string) (string, bool, error) {
	if idempotencyKey == "" {
		return "", false, nil
	}
	var txID *string
	err := e.pool.QueryRow(ctx,
		`SELECT tx_id::text FROM journal_postings WHERE idempotency_key = $1`,
		idempotencyKey).Scan(&txID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("posting tx id: %w", err)
	}
	if txID == nil {
		return "", true, nil
	}
	return *txID, true, nil
}

// ErrIdempotent indicates the IdempotencyKey collided with an existing posting.
var ErrIdempotent = errors.New("idempotent: posting already recorded")

// ErrInsufficientFunds indicates the posting would take a journal-derived
// account (a merchant wallet) below zero. User wallets get the equivalent
// guarantee from the CHECK constraints on their cached balance row.
var ErrInsufficientFunds = errors.New("insufficient funds")

// ErrCuentaCerrada: el asiento toca la cuenta de una persona o de un comercio
// cuyo dueno elimino su cuenta (migracion 077, ledger_accounts.closed_at). No
// se puede acreditar ni debitar: el dinero que llegara ahi no tendria dueno. Se
// resuelve aqui, en el unico lugar que traduce una persona a su cuenta, para
// que ningun camino que pase por el libro (transferencia, escrow, cobro QR)
// tenga que acordarse de comprobarlo. El cripto no pasa por el libro: lo frena
// la busqueda de quien recibe (qrpayment.PersonaDelQR).
var ErrCuentaCerrada = errors.New("la cuenta esta cerrada")

// errIdempotencyRace is an internal, retryable signal: a concurrent posting
// won the idempotency-key race. Retrying lets the top-level lookup return the
// winner's posting id as ErrIdempotent.
var errIdempotencyRace = errors.New("idempotency race")

func (e *Engine) postOnce(ctx context.Context, p *Posting) (string, error) {
	// READ COMMITTED + explicit `SELECT ... FOR UPDATE` on the affected wallet
	// rows (below, in sorted order). This is the canonical ledger locking
	// discipline for hot accounts: contending transfers QUEUE on the row lock
	// and apply sequentially, instead of aborting with serialization failures
	// the way SERIALIZABLE does under heavy single-account contention.
	// Correctness still holds: the per-posting balance is enforced by a
	// deferred DB trigger, idempotency by a UNIQUE constraint, and the balance
	// cache is a commutative `+= delta` on a locked row.
	tx, err := e.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// 1. Insert posting; on idempotency-key collision return the existing id.
	if p.IdempotencyKey != "" {
		var existing string
		err := tx.QueryRow(ctx,
			`SELECT id::text FROM journal_postings WHERE idempotency_key = $1`,
			p.IdempotencyKey,
		).Scan(&existing)
		if err == nil {
			return existing, ErrIdempotent
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("idempotency lookup: %w", err)
		}
	}

	// Pre-lock the affected user wallet rows in a deterministic (sorted) order
	// with SELECT ... FOR UPDATE. Concurrent postings touching the same wallet
	// then QUEUE on the row lock instead of racing and aborting with a
	// serialization failure — this is what makes a "hot" account survive a
	// burst of contending transfers. Sorted order also rules out deadlocks.
	lockUsers := make([]string, 0, len(p.Entries))
	seenUser := make(map[string]bool, len(p.Entries))
	for _, en := range p.Entries {
		if en.Account.UserID == "" || seenUser[en.Account.UserID] {
			continue
		}
		seenUser[en.Account.UserID] = true
		lockUsers = append(lockUsers, en.Account.UserID)
	}
	sort.Strings(lockUsers)
	for _, uid := range lockUsers {
		if _, err := tx.Exec(ctx,
			`SELECT 1 FROM wallets WHERE user_id = $1::uuid FOR UPDATE`, uid,
		); err != nil {
			return "", fmt.Errorf("lock wallet %s: %w", uid, err)
		}
	}

	// Pre-lock the affected merchant account rows too — AFTER the user wallets,
	// so every posting acquires locks in one global order (users, then
	// merchants) and cannot deadlock. A merchant balance is derived from the
	// journal (no cached row with a CHECK), so the negativity check before
	// commit is only race-free because contending postings queue here first.
	// Zero rows locked is fine: the account may not exist yet — a first-ever
	// credit provisions it inside this tx, and a debit against a still-missing
	// account fails the negativity check anyway.
	//
	// La fila se toma con un UPDATE que no cambia nada, no con FOR UPDATE: el
	// dia 0 de la eliminacion de cuenta corre SERIALIZABLE, lee el saldo del
	// comercio en el diario y cierra esta misma fila. Un FOR UPDATE de otra
	// transaccion que ya confirmo no le causa conflicto, asi que un cobro que
	// entrara entre su lectura y su cierre dejaria el comercio cerrado con
	// dinero adentro. Con una version nueva de la fila, su UPDATE falla por
	// serializacion, reintenta y ve el cobro.
	type merchantAccountKey struct{ merchantID, currency string }
	lockMerchants := make([]merchantAccountKey, 0, len(p.Entries))
	seenMerchant := make(map[merchantAccountKey]bool, len(p.Entries))
	for _, en := range p.Entries {
		if en.Account.MerchantID == "" {
			continue
		}
		k := merchantAccountKey{en.Account.MerchantID, en.Currency}
		if seenMerchant[k] {
			continue
		}
		seenMerchant[k] = true
		lockMerchants = append(lockMerchants, k)
	}
	sort.Slice(lockMerchants, func(i, j int) bool {
		if lockMerchants[i].merchantID != lockMerchants[j].merchantID {
			return lockMerchants[i].merchantID < lockMerchants[j].merchantID
		}
		return lockMerchants[i].currency < lockMerchants[j].currency
	})
	for _, k := range lockMerchants {
		if _, err := tx.Exec(ctx,
			`UPDATE ledger_accounts SET closed_at = closed_at
			  WHERE merchant_id = $1::uuid AND currency = $2 AND type = 'merchant_wallet'`,
			k.merchantID, k.currency,
		); err != nil {
			return "", fmt.Errorf("lock merchant account %s/%s: %w", k.merchantID, k.currency, err)
		}
	}

	// El dinero de prueba de las cuentas de revision no sale de ellas, ni entra
	// el de nadie mas (revision.go).
	if err := exigirCircuito(ctx, tx, p); err != nil {
		return "", err
	}

	postingID := uuid.New().String()
	metadataJSON := metadataToJSON(p.Metadata)
	_, err = tx.Exec(ctx,
		`INSERT INTO journal_postings (id, tx_id, description, metadata, idempotency_key, created_by)
		 VALUES ($1::uuid, NULLIF($2,'')::uuid, $3, $4::jsonb, NULLIF($5,''), NULLIF($6,'')::uuid)`,
		postingID, p.TxID, p.Description, metadataJSON, p.IdempotencyKey, p.CreatedBy,
	)
	if err != nil {
		// Under READ COMMITTED a concurrent insert of the same idempotency key
		// surfaces as a UNIQUE violation here (the duplicate INSERT blocks until
		// the winner commits, then fails 23505). Flag it for a retry — the next
		// attempt's idempotency lookup returns the winner's posting id.
		var pgErr *pgconn.PgError
		if p.IdempotencyKey != "" && errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return "", errIdempotencyRace
		}
		return "", fmt.Errorf("insert posting: %w", err)
	}

	// 2. Resolve every account_id and insert entries.
	// Per-currency balance cache deltas keyed by userID.
	type cacheKey struct{ userID, currency string }
	cacheDelta := map[cacheKey]int64{}
	// Merchant accounts debited by this posting; each one gets a negativity
	// check before commit.
	debitedMerchantAccounts := map[string]bool{}

	for _, en := range p.Entries {
		accountID, isUserWallet, normalBalance, err := e.resolveAccount(ctx, tx, en)
		if err != nil {
			return "", err
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO journal_entries (posting_id, account_id, direction, amount_minor, currency)
			 VALUES ($1::uuid, $2::uuid, $3, $4, $5)`,
			postingID, accountID, string(en.Side), en.AmountMinor, en.Currency,
		)
		if err != nil {
			return "", fmt.Errorf("insert entry: %w", err)
		}

		if isUserWallet {
			// User wallets are credit-normal: +credit / -debit increases their balance.
			signed := en.AmountMinor
			if (normalBalance == "credit" && en.Side == Debit) ||
				(normalBalance == "debit" && en.Side == Credit) {
				signed = -signed
			}
			cacheDelta[cacheKey{en.Account.UserID, en.Currency}] += signed
		}
		if en.Account.MerchantID != "" && en.Side == Debit {
			debitedMerchantAccounts[accountID] = true
		}
	}

	// 3. Apply balance-cache deltas in a DETERMINISTIC order. Go map iteration
	//    is randomized, so two concurrent postings touching the same wallets
	//    could lock the rows in opposite order and DEADLOCK (40P01). Sorting by
	//    account key makes every posting acquire locks in the same order, so
	//    only clean serialization failures (40001) remain — which we retry.
	keys := make([]cacheKey, 0, len(cacheDelta))
	for k := range cacheDelta {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].userID != keys[j].userID {
			return keys[i].userID < keys[j].userID
		}
		return keys[i].currency < keys[j].currency
	})
	for _, k := range keys {
		if err := applyWalletDelta(ctx, tx, k.userID, k.currency, cacheDelta[k]); err != nil {
			return "", err
		}
	}

	// Merchant accounts have no cached row for a CHECK constraint to guard, so
	// enforce non-negativity here, inside the posting tx: with the merchant row
	// locks above serializing contenders, read-sum-decide cannot race. This is
	// what stops two concurrent withdrawals from overdrawing a shop's balance.
	for accountID := range debitedMerchantAccounts {
		var bal int64
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount_minor
			                          ELSE -amount_minor END), 0)
			   FROM journal_entries WHERE account_id = $1::uuid`,
			accountID,
		).Scan(&bal); err != nil {
			return "", fmt.Errorf("merchant negativity check: %w", err)
		}
		if bal < 0 {
			return "", fmt.Errorf("%w: merchant account balance would be %d", ErrInsufficientFunds, bal)
		}
	}

	// El gancho del modulo que pidio el asiento, con el libro ya cuadrado y
	// antes de confirmar: si falla, no se mueve el dinero.
	if p.EnLaMismaTx != nil {
		if err := p.EnLaMismaTx(ctx, tx); err != nil {
			return "", fmt.Errorf("en la misma tx: %w", err)
		}
	}

	// COMMIT — deferred constraint trigger validates posting balance here.
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	return postingID, nil
}

// resolveAccount returns (account_id, isUserWallet, normalBalance, err).
// For user wallets it auto-provisions the account if missing (idempotent).
func (e *Engine) resolveAccount(ctx context.Context, tx pgx.Tx, en Entry) (string, bool, string, error) {
	set := 0
	for _, isSet := range []bool{en.Account.UserID != "", en.Account.MerchantID != "", en.Account.SystemCode != ""} {
		if isSet {
			set++
		}
	}
	if set > 1 {
		return "", false, "", errors.New("entry account: only one of UserID/MerchantID/SystemCode allowed")
	}
	if en.Account.MerchantID != "" {
		// Merchant wallet. Returns isUserWallet=false so the engine does not try
		// to apply a delta to the users' `wallets` cache — a merchant balance is
		// derived from the journal instead.
		var id, nb string
		var cerrada bool
		err := tx.QueryRow(ctx,
			`SELECT id::text, normal_balance, closed_at IS NOT NULL FROM ledger_accounts
			 WHERE merchant_id = $1::uuid AND currency = $2 AND type = 'merchant_wallet'`,
			en.Account.MerchantID, en.Currency,
		).Scan(&id, &nb, &cerrada)
		if err == nil {
			if cerrada {
				return "", false, "", ErrCuentaCerrada
			}
			return id, false, nb, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, "", err
		}
		// El conflicto devuelve la fila que ya existia, que pudo haberla creado
		// cerrada otra transaccion entre el SELECT y este INSERT (la solicitud de
		// eliminacion provisiona cerradas las que faltan): se vuelve a mirar.
		code := fmt.Sprintf("MERCHANT:%s:%s", en.Account.MerchantID, en.Currency)
		err = tx.QueryRow(ctx,
			`INSERT INTO ledger_accounts (code, type, merchant_id, currency, normal_balance)
			 VALUES ($1, 'merchant_wallet', $2::uuid, $3, 'credit')
			 ON CONFLICT (code) DO UPDATE SET code = EXCLUDED.code
			 RETURNING id::text, normal_balance, closed_at IS NOT NULL`,
			code, en.Account.MerchantID, en.Currency,
		).Scan(&id, &nb, &cerrada)
		if err != nil {
			return "", false, "", fmt.Errorf("provision merchant account: %w", err)
		}
		if cerrada {
			return "", false, "", ErrCuentaCerrada
		}
		return id, false, nb, nil
	}
	if en.Account.SystemCode != "" {
		var id, nb string
		err := tx.QueryRow(ctx,
			`SELECT id::text, normal_balance FROM ledger_accounts WHERE code = $1`,
			string(en.Account.SystemCode),
		).Scan(&id, &nb)
		if err != nil {
			return "", false, "", fmt.Errorf("system account %s not found: %w", en.Account.SystemCode, err)
		}
		return id, false, nb, nil
	}
	if en.Account.UserID == "" {
		return "", false, "", errors.New("entry account: empty")
	}
	// User wallet account
	var id, nb string
	var cerrada bool
	err := tx.QueryRow(ctx,
		`SELECT id::text, normal_balance, closed_at IS NOT NULL FROM ledger_accounts
		 WHERE user_id = $1::uuid AND currency = $2 AND type = 'user_wallet'`,
		en.Account.UserID, en.Currency,
	).Scan(&id, &nb, &cerrada)
	if err == nil {
		if cerrada {
			return "", false, "", ErrCuentaCerrada
		}
		return id, true, nb, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, "", err
	}
	// Provision on the fly (race-safe via ON CONFLICT).
	code := fmt.Sprintf("USER:%s:%s", en.Account.UserID, en.Currency)
	err = tx.QueryRow(ctx,
		`INSERT INTO ledger_accounts (code, type, user_id, currency, normal_balance)
		 VALUES ($1, 'user_wallet', $2::uuid, $3, 'credit')
		 ON CONFLICT (code) DO UPDATE SET code = EXCLUDED.code
		 RETURNING id::text, normal_balance, closed_at IS NOT NULL`,
		code, en.Account.UserID, en.Currency,
	).Scan(&id, &nb, &cerrada)
	if err != nil {
		return "", false, "", fmt.Errorf("provision user account: %w", err)
	}
	if cerrada {
		return "", false, "", ErrCuentaCerrada
	}
	return id, true, nb, nil
}

func applyWalletDelta(ctx context.Context, tx pgx.Tx, userID, currency string, delta int64) error {
	if delta == 0 {
		return nil
	}
	var col string
	switch strings.ToUpper(currency) {
	case "CRC":
		col = "balance_crc"
	case "USD":
		col = "balance_usd"
	default:
		// Other currencies use regional_wallets.
		return applyRegionalWalletDelta(ctx, tx, userID, currency, delta)
	}
	res, err := tx.Exec(ctx,
		fmt.Sprintf(`UPDATE wallets SET %[1]s = %[1]s + $2, updated_at = NOW(), version = version + 1
		             WHERE user_id = $1::uuid`, col),
		userID, delta,
	)
	if err != nil {
		return fmt.Errorf("apply wallet delta: %w", err)
	}
	if res.RowsAffected() == 0 {
		// Sin fila no hay de donde descontar. Y el INSERT de abajo no sirve
		// para restar: Postgres evalua los CHECK de saldo no negativo (018)
		// sobre la fila que PROPONE el INSERT, antes de resolver el ON
		// CONFLICT, asi que un delta negativo falla aunque otra transaccion
		// haya creado la fila con saldo en ese instante. Es el mismo defecto
		// que impedia vender cripto; el aprovisionamiento queda solo para
		// abonar.
		if delta < 0 {
			return fmt.Errorf("%w: no wallet to debit for user %s", ErrInsufficientFunds, userID)
		}
		// Auto-provision wallets row for users created before wallets existed.
		_, err = tx.Exec(ctx,
			`INSERT INTO wallets (id, user_id, balance_crc, balance_usd)
			 VALUES (gen_random_uuid(), $1::uuid,
			         CASE WHEN $2 = 'CRC' THEN $3 ELSE 0 END,
			         CASE WHEN $2 = 'USD' THEN $3 ELSE 0 END)
			 ON CONFLICT (user_id) DO UPDATE
			   SET balance_crc = wallets.balance_crc + CASE WHEN $2='CRC' THEN $3 ELSE 0 END,
			       balance_usd = wallets.balance_usd + CASE WHEN $2='USD' THEN $3 ELSE 0 END,
			       version = wallets.version + 1, updated_at = NOW()`,
			userID, currency, delta,
		)
		if err != nil {
			return fmt.Errorf("provision+apply wallet delta: %w", err)
		}
	}
	return nil
}

func applyRegionalWalletDelta(ctx context.Context, tx pgx.Tx, userID, currency string, delta int64) error {
	res, err := tx.Exec(ctx,
		`UPDATE regional_wallets SET balance = balance + $3, updated_at = NOW()
		 WHERE user_id = $1::uuid AND currency = $2`,
		userID, currency, delta,
	)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return fmt.Errorf("no regional wallet for user %s currency %s", userID, currency)
	}
	return nil
}

func validatePosting(p *Posting) error {
	if p == nil {
		return errors.New("posting is nil")
	}
	if p.Description == "" {
		return errors.New("posting description required")
	}
	if len(p.Entries) < 2 {
		return errors.New("posting needs >= 2 entries")
	}
	balances := map[string]int64{}
	for _, e := range p.Entries {
		if e.AmountMinor <= 0 {
			return fmt.Errorf("entry amount must be positive (got %d)", e.AmountMinor)
		}
		if e.Side != Debit && e.Side != Credit {
			return fmt.Errorf("entry side must be debit/credit (got %q)", e.Side)
		}
		if e.Currency == "" {
			return errors.New("entry currency required")
		}
		if (e.Account.SystemCode == SystemReviewCRC || e.Account.SystemCode == SystemReviewUSD) && !p.EmisionDeRevision {
			return ErrCircuitoDeRevision
		}
		sign := int64(1)
		if e.Side == Credit {
			sign = -1
		}
		balances[e.Currency] += sign * e.AmountMinor
	}
	for cur, bal := range balances {
		if bal != 0 {
			return fmt.Errorf("posting unbalanced for %s: net=%d (debits-credits)", cur, bal)
		}
	}
	return nil
}

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40001", // serialization_failure
			"40P01": // deadlock_detected
			return true
		}
	}
	return false
}

func metadataToJSON(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	var b strings.Builder
	b.WriteByte('{')
	first := true
	for k, v := range m {
		if !first {
			b.WriteByte(',')
		}
		first = false
		fmt.Fprintf(&b, "%q:", k)
		switch tv := v.(type) {
		case string:
			fmt.Fprintf(&b, "%q", tv)
		case int, int64, int32:
			fmt.Fprintf(&b, "%d", tv)
		case float64:
			fmt.Fprintf(&b, "%v", tv)
		case bool:
			fmt.Fprintf(&b, "%t", tv)
		default:
			fmt.Fprintf(&b, "%q", fmt.Sprintf("%v", tv))
		}
	}
	b.WriteByte('}')
	return b.String()
}
