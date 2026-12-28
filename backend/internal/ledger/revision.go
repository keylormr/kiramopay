package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// El circuito de revision.
//
// Google Play y App Store revisan la app con una cuenta que tiene dinero de
// prueba (users.cuenta_revision, migracion 093). Ese dinero no puede llegar a
// una persona ni a un comercio de verdad, y el de ellos no puede entrar ahi. El
// candado vive en el libro, y no en cada modulo, porque por aqui pasa TODO lo
// que mueve dinero: una transferencia, un cobro QR, un acuerdo, un retiro. Un
// modulo nuevo que se olvide de preguntar igual queda frenado.
//
// La regla son dos:
//
//   - Si un asiento toca una cuenta de revision (la de una persona o la de un
//     comercio suyo), todas las cuentas de personas y de comercios que toca son
//     de revision.
//   - De las cuentas del sistema solo puede tocar las que GUARDAN el dinero de
//     la persona y se lo devuelven: el escrow y los ahorros. Ninguna de las que
//     lo sacan (reserva, exterior, comisiones) ni de las que lo regalan
//     (promociones).
//
// Con eso, lo que hay en el circuito es siempre lo que se emitio. La unica
// entrada es la emision (Posting.EmisionDeRevision), que sale de SYSTEM:REVIEW.

const (
	// SystemReviewCRC y SystemReviewUSD llevan la cuenta del dinero de prueba:
	// su saldo, en negativo, es lo emitido en esa moneda.
	SystemReviewCRC SystemAccountCode = "SYSTEM:REVIEW:CRC"
	SystemReviewUSD SystemAccountCode = "SYSTEM:REVIEW:USD"
)

// ReviewFor devuelve la cuenta del dinero de prueba de la moneda.
func ReviewFor(currency string) SystemAccountCode {
	if currency == "USD" {
		return SystemReviewUSD
	}
	return SystemReviewCRC
}

// ErrCircuitoDeRevision: una cuenta de revision intento mover su dinero de
// prueba fuera del circuito. Lo recibe solo ella. Cuando el que paga es una
// persona de verdad y quien recibe es la cuenta de revision, el rechazo es
// ErrCuentaCerrada: para esa persona es una cuenta que no puede recibir, y no
// tiene por que saber cual es.
var ErrCircuitoDeRevision = errors.New("this account can only move test money between the review accounts")

// custodias son las cuentas del sistema que un asiento de revision puede tocar.
var custodias = map[SystemAccountCode]bool{
	SystemEscrowCRC:  true,
	SystemEscrowUSD:  true,
	SystemSavingsCRC: true,
	SystemSavingsUSD: true,
}

// deEmision son las que toca la emision del dinero de prueba: solo de donde sale.
var deEmision = map[SystemAccountCode]bool{
	SystemReviewCRC: true,
	SystemReviewUSD: true,
}

// consulta es lo que necesitan estas lecturas; lo cumplen el pool y una tx.
type consulta interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// deRevision devuelve cuales de esas personas y de esos comercios son del
// circuito. Es una sola ida a la base por asiento, por llave primaria. No hace
// falta bloquear las filas: la marca se fija al crear la cuenta y un disparador
// impide cambiarla, y un comercio no cambia de dueno.
func deRevision(ctx context.Context, q consulta, usuarios, comercios []string) (map[Account]bool, error) {
	var us, cs []string
	if err := q.QueryRow(ctx, `
		SELECT ARRAY(SELECT u.id::text FROM users u
		              WHERE u.id = ANY($1::uuid[]) AND u.cuenta_revision),
		       ARRAY(SELECT m.id::text FROM qr_merchants m JOIN users u ON u.id = m.user_id
		              WHERE m.id = ANY($2::uuid[]) AND u.cuenta_revision)`,
		usuarios, comercios,
	).Scan(&us, &cs); err != nil {
		return nil, fmt.Errorf("review circuit lookup: %w", err)
	}
	out := make(map[Account]bool, len(us)+len(cs))
	for _, id := range us {
		out[Account{UserID: id}] = true
	}
	for _, id := range cs {
		out[Account{MerchantID: id}] = true
	}
	return out, nil
}

// exigirCircuito aplica la regla a un asiento, dentro de su transaccion.
func exigirCircuito(ctx context.Context, q consulta, p *Posting) error {
	usuarios, comercios := make([]string, 0, len(p.Entries)), make([]string, 0, len(p.Entries))
	for _, en := range p.Entries {
		if en.Account.UserID != "" {
			usuarios = append(usuarios, en.Account.UserID)
		}
		if en.Account.MerchantID != "" {
			comercios = append(comercios, en.Account.MerchantID)
		}
	}
	if len(usuarios)+len(comercios) == 0 {
		if p.EmisionDeRevision {
			return ErrCircuitoDeRevision
		}
		return nil
	}
	marcadas, err := deRevision(ctx, q, usuarios, comercios)
	if err != nil {
		return err
	}
	return juzgarCircuito(p, marcadas)
}

// juzgarCircuito decide con las cuentas de revision ya identificadas. Va aparte
// de la consulta para poder probar la regla sin base.
func juzgarCircuito(p *Posting, marcadas map[Account]bool) error {
	if len(marcadas) == 0 && !p.EmisionDeRevision {
		return nil
	}
	permitidas := custodias
	if p.EmisionDeRevision {
		permitidas = deEmision
	}
	fuera, pagaDeFuera := false, false
	for _, en := range p.Entries {
		if en.Account.SystemCode != "" {
			if !permitidas[en.Account.SystemCode] {
				fuera = true
			}
			continue
		}
		if marcadas[en.Account] {
			continue
		}
		fuera = true
		if en.Side == Debit {
			pagaDeFuera = true
		}
	}
	switch {
	case pagaDeFuera:
		return fmt.Errorf("%w: es una cuenta de revision", ErrCuentaCerrada)
	case fuera:
		return ErrCircuitoDeRevision
	}
	return nil
}

// MismoCircuito dice si el dinero puede pasar de quien paga a quien recibe: los
// dos del circuito de revision, o ninguno. Es la comprobacion rapida, para
// rechazar antes de escribir filas o de abrir un acuerdo; la que decide es la
// del asiento. Una cuenta que no existe cuenta como normal: de eso avisa quien
// la busca.
//
// Devuelve el mismo error que daria el asiento: ErrCircuitoDeRevision si quien
// paga es la cuenta de revision, ErrCuentaCerrada si es quien recibe.
func (e *Engine) MismoCircuito(ctx context.Context, paga, recibe Account) error {
	if e == nil || e.pool == nil {
		return nil
	}
	var usuarios, comercios []string
	for _, c := range []Account{paga, recibe} {
		if c.UserID != "" {
			usuarios = append(usuarios, c.UserID)
		}
		if c.MerchantID != "" {
			comercios = append(comercios, c.MerchantID)
		}
	}
	marcadas, err := deRevision(ctx, e.pool, usuarios, comercios)
	if err != nil {
		return err
	}
	switch {
	case marcadas[paga] == marcadas[recibe]:
		return nil
	case marcadas[paga]:
		return ErrCircuitoDeRevision
	default:
		return fmt.Errorf("%w: es una cuenta de revision", ErrCuentaCerrada)
	}
}

// EsDeRevision dice si la cuenta es del circuito de revision.
func (e *Engine) EsDeRevision(ctx context.Context, userID string) (bool, error) {
	if e == nil || e.pool == nil {
		return false, nil
	}
	marcadas, err := deRevision(ctx, e.pool, []string{userID}, nil)
	if err != nil {
		return false, err
	}
	return marcadas[Account{UserID: userID}], nil
}
