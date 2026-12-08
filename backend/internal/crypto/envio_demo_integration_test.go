package crypto_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kiramopay/backend/internal/crypto"
	"github.com/kiramopay/backend/internal/testutil"
)

// Una cuenta de demostracion no le envia cripto a una cuenta normal.
//
// La cuenta de demostracion compra con la pausa encendida, y lo que compra no
// tiene nada detras. Enviado a una cuenta normal, esa lo vendia por colones:
// dinero nacido de la nada en una cuenta real. Estas pruebas vigilan que ese
// envio no ocurra, que el resto de los envios siga igual y que el reintento de
// lo que ya se hizo se siga contestando.

// marcarDemo marca la cuenta como de demostracion, como lo hacen las
// migraciones 058, 069 y 084: ninguna ruta de la API escribe esa columna.
func (e *entornoDeEnvio) marcarDemo(t *testing.T, userID string, demo bool) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE users SET demo_login = $2 WHERE id = $1::uuid`, userID, demo); err != nil {
		t.Fatalf("marcar demo_login=%v en %s: %v", demo, userID, err)
	}
}

// receptorDemo cambia a quien recibe por una cuenta de demostracion y devuelve
// su id. El receptor que arma montarEnvio (SeedTestUser2) es administrador, y el
// CHECK chk_users_demo_login_no_admin (migraciones 058 y 084) solo deja marcar
// como de demostracion a un administrador si su nombre de usuario es keilor.
func (e *entornoDeEnvio) receptorDemo(t *testing.T) string {
	t.Helper()
	id := testutil.SeedTestUser3(t, e.pool)
	e.marcarDemo(t, id, true)
	e.quienRecibe = id
	e.qrDelReceptor = e.miCodigo(t, id)
	return id
}

func TestEnviarCripto_DeDemoANormalSeRechazaSinMoverNada(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDemo(t, e.quienEnvia, true)

	_, err := e.enviar(seEnvia, "envio-demo-1")
	if !errors.Is(err, crypto.ErrEnvioDeDemoAFuera) {
		t.Fatalf("error = %v, esperaba ErrEnvioDeDemoAFuera", err)
	}
	// Sin saldo movido, sin comision, sin fila de historial y sin aviso.
	e.exigirQueNadaSeMovio(t)
	if e.uif.veces != 0 {
		t.Fatalf("la UIF recibio %d avisos de un envio que no ocurrio", e.uif.veces)
	}
}

// La hoja de confirmacion no puede ofrecer un envio que despues se rechaza.
func TestEnviarCripto_LaCotizacionDeDemoANormalTambienSeRechaza(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDemo(t, e.quienEnvia, true)

	_, err := e.svc.PreviewSend(context.Background(), e.quienEnvia, &crypto.SendRequest{
		Asset: "BTC", Amount: seEnvia, QRData: e.qrDelReceptor,
	})
	if !errors.Is(err, crypto.ErrEnvioDeDemoAFuera) {
		t.Fatalf("PreviewSend = %v, esperaba ErrEnvioDeDemoAFuera", err)
	}
}

// El rechazo va antes que el saldo: a ese "no" no lo arregla tener mas saldo, y
// decirle "no te alcanza" a quien no puede enviar de todos modos lo manda a
// buscar saldo para nada.
func TestEnviarCripto_DeDemoANormalSinSaldoDiceElBloqueoNoElSaldo(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDemo(t, e.quienEnvia, true)

	_, err := e.enviar(d(5), "envio-demo-sin-saldo")
	if !errors.Is(err, crypto.ErrEnvioDeDemoAFuera) {
		t.Fatalf("error = %v, esperaba ErrEnvioDeDemoAFuera", err)
	}
	e.exigirQueNadaSeMovio(t)
}

func TestEnviarCripto_DeDemoADemoSigueAbierto(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDemo(t, e.quienEnvia, true)
	e.receptorDemo(t)

	if _, err := e.svc.PreviewSend(context.Background(), e.quienEnvia, &crypto.SendRequest{
		Asset: "BTC", Amount: seEnvia, QRData: e.qrDelReceptor,
	}); err != nil {
		t.Fatalf("cotizar de demo a demo: %v", err)
	}
	if _, err := e.enviar(seEnvia, "envio-demo-a-demo"); err != nil {
		t.Fatalf("enviar de demo a demo: %v", err)
	}
	e.exigirSaldos(t, d(1).Sub(bajaDelSaldo), seEnvia)
}

// Una cuenta normal le envia a cualquiera: a otra normal y tambien a una de
// demostracion, porque lo que entra a una cuenta de demostracion no crea nada
// en una cuenta real.
func TestEnviarCripto_DeNormalACualquieraSigueAbierto(t *testing.T) {
	e := montarEnvio(t)

	if _, err := e.enviar(seEnvia, "envio-normal-a-normal"); err != nil {
		t.Fatalf("enviar de normal a normal: %v", err)
	}
	e.exigirSaldos(t, d(1).Sub(bajaDelSaldo), seEnvia)

	normal := e.quienRecibe
	e.receptorDemo(t)
	if _, err := e.enviar(seEnvia, "envio-normal-a-demo"); err != nil {
		t.Fatalf("enviar de normal a demo: %v", err)
	}
	e.exigirSaldos(t, d(1).Sub(bajaDelSaldo.Mul(d(2))), seEnvia)
	if s := e.saldoDe(normal); !s.Equal(seEnvia) {
		t.Fatalf("saldo de la cuenta normal = %s, esperaba %s", s, seEnvia)
	}
}

// La respuesta del envio se perdio y, cuando el telefono reintenta, la cuenta
// ya es de demostracion: el envio que ya se hizo se contesta igual, porque no
// mueve nada nuevo. Una llave nueva ya no pasa.
func TestEnviarCripto_ElReintentoDeLoYaEnviadoSeContestaAunqueAhoraSeaDemo(t *testing.T) {
	e := montarEnvio(t)
	ctx := context.Background()

	primero, err := e.enviar(seEnvia, "envio-antes-de-demo")
	if err != nil {
		t.Fatalf("primer envio: %v", err)
	}
	e.marcarDemo(t, e.quienEnvia, true)

	reintento, err := e.enviar(seEnvia, "envio-antes-de-demo")
	if err != nil {
		t.Fatalf("reintento: %v", err)
	}
	if reintento.ID != primero.ID || !reintento.Replayed {
		t.Fatalf("el reintento no devolvio el envio hecho: id %s (esperaba %s), replayed=%v",
			reintento.ID, primero.ID, reintento.Replayed)
	}
	e.exigirSaldos(t, d(1).Sub(bajaDelSaldo), seEnvia)

	var comisiones int
	if err := e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM crypto_platform_fees`).Scan(&comisiones); err != nil {
		t.Fatalf("contar comisiones: %v", err)
	}
	if comisiones != 1 {
		t.Fatalf("se cobraron %d comisiones por un solo envio", comisiones)
	}
	if e.avisos.veces != 1 {
		t.Fatalf("se mandaron %d avisos por un solo envio", e.avisos.veces)
	}

	if _, err := e.enviar(seEnvia, "envio-despues-de-demo"); !errors.Is(err, crypto.ErrEnvioDeDemoAFuera) {
		t.Fatalf("envio nuevo: %v, esperaba ErrEnvioDeDemoAFuera", err)
	}
	e.exigirSaldos(t, d(1).Sub(bajaDelSaldo), seEnvia)
}

// El rechazo no gasta la llave: no deja ninguna fila que el reintento pueda
// devolver como si el envio se hubiera hecho. Reintentar con la misma llave se
// rechaza otra vez, y si la cuenta deja de ser de demostracion, la misma llave
// envia una sola vez.
func TestEnviarCripto_ElRechazoDeDemoNoGastaLaLlave(t *testing.T) {
	e := montarEnvio(t)
	e.marcarDemo(t, e.quienEnvia, true)

	for intento := 1; intento <= 2; intento++ {
		if _, err := e.enviar(seEnvia, "envio-demo-reintentado"); !errors.Is(err, crypto.ErrEnvioDeDemoAFuera) {
			t.Fatalf("intento %d: %v, esperaba ErrEnvioDeDemoAFuera", intento, err)
		}
	}
	e.exigirQueNadaSeMovio(t)

	e.marcarDemo(t, e.quienEnvia, false)
	hecho, err := e.enviar(seEnvia, "envio-demo-reintentado")
	if err != nil {
		t.Fatalf("la misma llave, ya sin demo: %v", err)
	}
	if hecho.Replayed {
		t.Fatal("el primer envio que de verdad ocurrio salio marcado como repetido")
	}
	e.exigirSaldos(t, d(1).Sub(bajaDelSaldo), seEnvia)
}
