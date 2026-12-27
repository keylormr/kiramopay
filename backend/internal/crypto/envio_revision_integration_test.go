package crypto_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kiramopay/backend/internal/crypto"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/qrpayment"
)

// La cuenta con la que revisan las tiendas y las demas no se envian cripto. El
// cripto no pasa por el libro, que es donde vive el candado del dinero
// (ledger/revision.go), asi que lleva su propia comprobacion.

// marcarDeRevision pone la marca, que en la base solo se puede escribir al crear
// la fila: por eso apaga el disparador que lo cuida.
func (e *entornoDeEnvio) marcarDeRevision(t *testing.T, userID string) {
	t.Helper()
	for _, sql := range []string{
		`ALTER TABLE users DISABLE TRIGGER trg_users_cuenta_revision_fija`,
		`UPDATE users SET role = 'user', demo_login = false, cuenta_revision = true WHERE id = '` + userID + `'`,
		`ALTER TABLE users ENABLE TRIGGER trg_users_cuenta_revision_fija`,
	} {
		if _, err := e.pool.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func TestEnviarCripto_LaCuentaDeRevisionNoEnviaAfuera(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDeRevision(t, e.quienEnvia)

	if _, err := e.enviar(seEnvia, "envio-revision-1"); !errors.Is(err, ledger.ErrCircuitoDeRevision) {
		t.Fatalf("error = %v, esperaba ErrCircuitoDeRevision", err)
	}
	if _, err := e.svc.PreviewSend(context.Background(), e.quienEnvia, &crypto.SendRequest{
		Asset: "BTC", Amount: seEnvia, QRData: e.qrDelReceptor,
	}); !errors.Is(err, ledger.ErrCircuitoDeRevision) {
		t.Fatalf("PreviewSend = %v, esperaba ErrCircuitoDeRevision", err)
	}
	e.exigirQueNadaSeMovio(t)
}

// A la persona se le contesta como con un codigo que no sirve: no tiene por que
// saber que esa cuenta es la de revision.
func TestEnviarCripto_NadieLeEnviaALaCuentaDeRevision(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDeRevision(t, e.quienRecibe)

	_, err := e.enviar(seEnvia, "envio-a-revision-1")
	if !errors.Is(err, qrpayment.ErrQRInvalido) || errors.Is(err, ledger.ErrCircuitoDeRevision) {
		t.Fatalf("error = %v, esperaba ErrQRInvalido", err)
	}
	e.exigirQueNadaSeMovio(t)
}

func TestEnviarCripto_EntreCuentasDeRevisionSigueAbierto(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDeRevision(t, e.quienEnvia)
	e.marcarDeRevision(t, e.quienRecibe)

	if _, err := e.enviar(seEnvia, "envio-entre-revision"); err != nil {
		t.Fatalf("enviar dentro del circuito: %v", err)
	}
	e.exigirSaldos(t, d(1).Sub(bajaDelSaldo), seEnvia)
}
