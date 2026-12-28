package revision

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kiramopay/backend/internal/escrow"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/transaction"
)

// Reponer deja la cuenta lista para la siguiente revision, cuando la anterior ya
// termino. La usan varias personas que no se conocen: sin esto, la segunda
// encontraria la billetera vacia, tres metas de ahorro ajenas o la cuenta en
// proceso de eliminacion.
//
// Devuelve false sin tocar nada si la cuenta no existe, si esta apagada o
// bloqueada, o si hay alguien usandola. No crea dinero: devuelve a la cuenta el
// que ya estaba en el circuito.
func (s *Service) Reponer(ctx context.Context) (bool, error) {
	var status string
	var enUso, apagada bool
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(u.status, 'active'),
		       EXISTS (SELECT 1 FROM refresh_tokens r
		                WHERE r.user_id = u.id AND r.issued_at > LOCALTIMESTAMP - make_interval(secs => $2)),
		       `+sqlLibroCerrado+`
		  FROM users u WHERE u.id = $1 AND u.cuenta_revision`,
		CuentaID, s.inactividad.Seconds(),
	).Scan(&status, &enUso, &apagada)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("leer la cuenta de revision: %w", err)
	}
	// Lo de apagada no lo dice siempre el estado: si alguien la desbloquea desde el
	// panel, vuelve a estar activa o en proceso de eliminacion. Reabrir el libro
	// es solo de encender.
	if enUso || apagada || (status != "active" && status != "pending_deletion") {
		return false, nil
	}

	if status == "pending_deletion" {
		// Va primero: mientras dura el plazo, sus cuentas del libro estan cerradas
		// y no reciben.
		if _, err := s.o.Eliminacion.Reactivar(ctx, CuentaID); err != nil {
			return false, fmt.Errorf("reactivar la cuenta de revision: %w", err)
		}
	}
	// Cada paso va por su lado: que uno falle no deja sin hacer los demas, y el
	// siguiente barrido vuelve a intentar.
	return true, errors.Join(
		s.cerrarAcuerdos(ctx),
		s.vaciarAhorros(ctx),
		s.devolverSaldos(ctx),
		s.limpiarPreferencias(ctx),
		s.guardarContacto(ctx),
	)
}

// cerrarAcuerdos devuelve lo retenido en los acuerdos que quien revisa dejo
// abiertos. Devuelve el vendedor, que es el contacto: el reembolso de un acuerdo
// lo hace siempre esa parte.
func (s *Service) cerrarAcuerdos(ctx context.Context) error {
	acuerdos, err := s.o.Acuerdos.List(ctx, ContactoID, 200)
	if err != nil {
		return fmt.Errorf("listar los acuerdos de prueba: %w", err)
	}
	var errs []error
	for _, a := range acuerdos {
		switch a.Status {
		case escrow.StatusPending:
			_, err = s.o.Acuerdos.Cancel(ctx, ContactoID, a.ID)
		case escrow.StatusFunded, escrow.StatusDisputed:
			_, err = s.o.Acuerdos.Refund(ctx, a.SellerID, a.ID)
		default:
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("cerrar el acuerdo %s: %w", a.ID, err))
		}
	}
	return errors.Join(errs...)
}

// vaciarAhorros elimina las metas, que es lo que devuelve su dinero a la
// billetera. No se conservan porque el plan gratuito admite tres: con las de la
// revision anterior, la siguiente no podria crear ninguna.
func (s *Service) vaciarAhorros(ctx context.Context) error {
	metas, err := s.o.Ahorros.List(ctx, CuentaID)
	if err != nil {
		return fmt.Errorf("listar las metas de prueba: %w", err)
	}
	var errs []error
	for _, m := range metas {
		if err := s.o.Ahorros.Delete(ctx, CuentaID, m.ID); err != nil {
			errs = append(errs, fmt.Errorf("vaciar la meta %s: %w", m.ID, err))
		}
	}
	return errors.Join(errs...)
}

// devolverSaldos trae de vuelta lo que recibieron el contacto y el comercio.
func (s *Service) devolverSaldos(ctx context.Context) error {
	var errs []error
	for _, o := range objetivos {
		var delContacto int64
		if err := s.pool.QueryRow(ctx,
			`SELECT CASE $2 WHEN 'USD' THEN balance_usd ELSE balance_crc END FROM wallets WHERE user_id = $1`,
			ContactoID, o.moneda,
		).Scan(&delContacto); err != nil {
			errs = append(errs, fmt.Errorf("leer el saldo del contacto: %w", err))
			continue
		}
		delComercio, err := s.o.Libro.MerchantBalance(ctx, ComercioID, o.moneda)
		if err != nil {
			errs = append(errs, fmt.Errorf("leer el saldo del comercio: %w", err))
			continue
		}
		var entradas []ledger.Entry
		if delContacto > 0 {
			entradas = append(entradas, ledger.Entry{
				Account: ledger.Account{UserID: ContactoID}, Side: ledger.Debit, AmountMinor: delContacto, Currency: o.moneda})
		}
		if delComercio > 0 {
			entradas = append(entradas, ledger.Entry{
				Account: ledger.Account{MerchantID: ComercioID}, Side: ledger.Debit, AmountMinor: delComercio, Currency: o.moneda})
		}
		total := max(delContacto, 0) + max(delComercio, 0)
		if total == 0 {
			continue
		}
		moneda := o.moneda
		if _, err := s.o.Libro.Post(ctx, &ledger.Posting{
			Description: "test balance returned for app review",
			TxID:        uuid.NewString(),
			CreatedBy:   CuentaID,
			Entries: append(entradas, ledger.Entry{
				Account: ledger.Account{UserID: CuentaID}, Side: ledger.Credit, AmountMinor: total, Currency: moneda}),
			EnLaMismaTx: func(ctx context.Context, tx pgx.Tx) error {
				return s.anotar(ctx, tx, transaction.TypeRefund, total, moneda, "Test balance returned")
			},
		}); err != nil {
			errs = append(errs, fmt.Errorf("devolver el saldo de prueba en %s: %w", moneda, err))
		}
	}
	return errors.Join(errs...)
}

// limpiarPreferencias quita lo que quien reviso dejo configurado y le cambiaria
// la app a quien sigue: el autenticador de su telefono y el idioma.
func (s *Service) limpiarPreferencias(ctx context.Context) error {
	for _, sql := range []string{
		`UPDATE user_totp SET enabled = false, disabled_at = COALESCE(disabled_at, NOW()), updated_at = NOW()
		  WHERE user_id = $1 AND enabled`,
		`UPDATE totp_recovery_codes SET invalidated_at = NOW()
		  WHERE user_id = $1 AND invalidated_at IS NULL`,
		`UPDATE users SET language = 'en', updated_at = NOW()
		  WHERE id = $1 AND language IS DISTINCT FROM 'en'`,
	} {
		if _, err := s.pool.Exec(ctx, sql, CuentaID); err != nil {
			return fmt.Errorf("limpiar las preferencias de la cuenta de revision: %w", err)
		}
	}
	return nil
}

// Poller repone la cuenta cada tanto y, si el arranque no pudo aplicar la
// configuracion, la aplica.
type Poller struct {
	svc      *Service
	interval time.Duration
	aplicada bool
}

// NewPoller cablea el barrido. aplicada dice si Aplicar ya salio bien al
// arrancar. Una vez aplicada no se repite: durante un despliegue conviven la
// instancia nueva y la vieja, y si la vieja siguiera aplicando la suya, volveria
// a encender la cuenta que la nueva acaba de apagar.
func NewPoller(svc *Service, interval time.Duration, aplicada bool) *Poller {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	return &Poller{svc: svc, interval: interval, aplicada: aplicada}
}

// Run bloquea hasta que se cancele ctx, barriendo en cada tick. Mientras la
// configuracion no se haya aplicado insiste mas seguido: puede ser la que apaga
// la cuenta.
func (p *Poller) Run(ctx context.Context) {
	for {
		espera := p.interval
		if !p.aplicada {
			espera = min(espera, reintentoDeAplicar)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(espera):
			p.tick(ctx)
		}
	}
}

func (p *Poller) tick(ctx context.Context) {
	if !p.aplicada {
		conPlazo, cancelar := context.WithTimeout(ctx, reintentoDeAplicar)
		ok, err := p.svc.AplicarConTurno(conPlazo)
		cancelar()
		if err != nil {
			p.svc.log.Error("cuenta de revision: no se pudo aplicar la configuracion", "error", err.Error())
		}
		p.aplicada = ok && err == nil
		return
	}
	if err := p.svc.ReponerConTurno(ctx); err != nil {
		p.svc.log.Error("cuenta de revision: no se pudo reponer", "error", err.Error())
	}
}
