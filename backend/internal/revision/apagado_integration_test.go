package revision

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/google/uuid"

	"github.com/kiramopay/backend/internal/accountdeletion"
	"github.com/kiramopay/backend/internal/auth"
	"github.com/kiramopay/backend/internal/escrow"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/savings"
	"github.com/kiramopay/backend/pkg/hash"
)

// Apagar la cuenta cierra tambien las cuentas del libro de los tres (App
// Reviewer, Test Contact y Test Store). Es lo unico de su encierro que respeta
// una version de la API anterior a la cuenta de revision: el candado de
// internal/ledger/revision.go ahi no existe.

var codigosDelCircuito = []string{
	"USER:" + CuentaID + ":CRC", "USER:" + CuentaID + ":USD",
	"USER:" + ContactoID + ":CRC", "USER:" + ContactoID + ":USD",
	"MERCHANT:" + ComercioID + ":CRC", "MERCHANT:" + ComercioID + ":USD",
}

// cuentasDelLibro devuelve cuando se cerro cada cuenta de personas y comercios,
// o "" si esta abierta: las del circuito o todas las demas.
func (m *montaje) cuentasDelLibro(t *testing.T, delCircuito bool) map[string]string {
	t.Helper()
	filas, err := m.pool.Query(context.Background(), `
		SELECT code, COALESCE(closed_at::text, '') FROM ledger_accounts
		 WHERE type IN ('user_wallet', 'merchant_wallet') AND (code = ANY($1)) = $2`, codigosDelCircuito, delCircuito)
	if err != nil {
		t.Fatal(err)
	}
	defer filas.Close()
	out := map[string]string{}
	for filas.Next() {
		var codigo, cerrada string
		if err := filas.Scan(&codigo, &cerrada); err != nil {
			t.Fatal(err)
		}
		out[codigo] = cerrada
	}
	if err := filas.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// exigirLibro comprueba que las seis cuentas del circuito existen y estan todas
// cerradas, o todas abiertas.
func (m *montaje) exigirLibro(t *testing.T, cuando string, cerradas bool) map[string]string {
	t.Helper()
	hay := m.cuentasDelLibro(t, true)
	for _, codigo := range codigosDelCircuito {
		cerradaEn, existe := hay[codigo]
		if !existe || (cerradaEn != "") != cerradas {
			t.Errorf("%s: %s existe=%v, cerrada=%q; se esperaba cerrada=%v", cuando, codigo, existe, cerradaEn, cerradas)
		}
	}
	return hay
}

func (m *montaje) ejecutar(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := m.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// marcar pone o quita users.cuenta_revision, que en la base no se puede cambiar:
// por eso apaga un momento el disparador que lo cuida. Sin la marca, el candado
// del libro no ve ninguna cuenta de revision, que es como la veria una version
// anterior.
func (m *montaje) marcar(t *testing.T, marcada bool, ids ...string) {
	t.Helper()
	m.ejecutar(t, `ALTER TABLE users DISABLE TRIGGER trg_users_cuenta_revision_fija`)
	_, err := m.pool.Exec(context.Background(), `UPDATE users SET cuenta_revision = $1 WHERE id = ANY($2::uuid[])`, marcada, ids)
	m.ejecutar(t, `ALTER TABLE users ENABLE TRIGGER trg_users_cuenta_revision_fija`)
	if err != nil {
		t.Fatal(err)
	}
}

// romper hace fallar cualquier escritura de ledger_accounts que no cumpla la
// condicion, para cortar un cierre a la mitad. Devuelve como arreglarlo.
func (m *montaje) romper(t *testing.T, condicion string) (arreglar func()) {
	t.Helper()
	m.ejecutar(t, `ALTER TABLE ledger_accounts ADD CONSTRAINT chk_prueba_a_medias CHECK (`+condicion+`) NOT VALID`)
	arreglar = func() {
		if _, err := m.pool.Exec(context.Background(),
			`ALTER TABLE ledger_accounts DROP CONSTRAINT IF EXISTS chk_prueba_a_medias`); err != nil {
			t.Errorf("quitar la condicion de prueba: %v", err)
		}
	}
	t.Cleanup(arreglar)
	return arreglar
}

// asentar es un pago directo al libro, sin ningun modulo en el medio.
func (m *montaje) asentar(paga string, recibe ledger.Account, moneda string, monto int64) error {
	_, err := m.libro.Post(context.Background(), &ledger.Posting{
		Description: "pago de una persona", TxID: uuid.NewString(), CreatedBy: paga,
		Entries: []ledger.Entry{
			{Account: ledger.Account{UserID: paga}, Side: ledger.Debit, AmountMinor: monto, Currency: moneda},
			{Account: recibe, Side: ledger.Credit, AmountMinor: monto, Currency: moneda},
		},
	})
	return err
}

// pedirEliminacion hace lo que haria quien revisa para probar la eliminacion:
// vacia la cuenta, porque con saldo no se puede, y la pide.
func (m *montaje) pedirEliminacion(t *testing.T) {
	t.Helper()
	if err := m.enviar(CuentaID, telefonoDeContacto, objetivoCRC); err != nil {
		t.Fatalf("vaciar los colones: %v", err)
	}
	if err := m.pagarQR(CuentaID, QRDelComercioUSD, objetivoUSD); err != nil {
		t.Fatalf("vaciar los dolares: %v", err)
	}
	m.eliminar(t, CuentaID, contrasenaDePrueba)
}

func (m *montaje) eliminar(t *testing.T, userID, contrasena string) {
	t.Helper()
	const correo = "reviewer@example.com"
	if _, err := m.elimina.EliminarMiCuenta(context.Background(), userID, accountdeletion.Confirmacion{
		Password: contrasena, AceptaPlazo: true, CorreoParaRespuesta: correo, ConfirmacionCorreo: correo,
	}); err != nil {
		t.Fatalf("pedir la eliminacion: %v", err)
	}
}

// personaQueSeFue es alguien con un comercio que elimino su cuenta: sus cuentas
// del libro llevan la misma marca que usa apagar.
func (m *montaje) personaQueSeFue(t *testing.T) {
	t.Helper()
	const contrasena = "Se-Fue-De-Aqui-1"
	cifrada, err := hash.HashPin(contrasena)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	m.ejecutar(t, `
		INSERT INTO users (id, cedula_enc, cedula_hash, phone_enc, phone_hash, first_name, last_name, password_hash, status, kyc_level)
		VALUES ($1, fn_pii_encrypt('700000042'), fn_pii_hmac('700000042'), fn_pii_encrypt('+50688884242'), fn_pii_hmac('+50688884242'),
		        'Persona', 'Que Se Fue', $2, 'active', 1)`, id, cifrada)
	m.ejecutar(t, `INSERT INTO wallets (id, user_id, balance_crc, balance_usd) VALUES ($1, $2, 0, 0)`, uuid.NewString(), id)
	m.ejecutar(t, `
		INSERT INTO qr_merchants (user_id, name, category, qr_code, verification_status)
		VALUES ($1, 'Pulperia Vieja', 'retail', 'MRC-vieja', 'verified')`, id)
	m.eliminar(t, id, contrasena)
}

func (m *montaje) apagar(t *testing.T) {
	t.Helper()
	if err := m.servicio("", "").Aplicar(context.Background()); err != nil {
		t.Fatalf("apagar: %v", err)
	}
}

// ── Lo que tiene que pasar en una version anterior ─────────────────────────

// La prueba clave. Una version anterior no conoce la marca ni el candado: lo
// unico que puede parar el pago de una persona es la cuenta cerrada.
func TestApagada_NadieLesPagaAunqueNoHayaCandado(t *testing.T) {
	m, _ := encendido(t)
	contacto, comercio := ledger.Account{UserID: ContactoID}, ledger.Account{MerchantID: ComercioID}

	// Control: sin la marca y encendida, el pago ENTRA. Es lo que dejaria pasar
	// una version anterior, y prueba que lo de abajo no lo rechaza el candado.
	// Va solo en colones: en dolares ninguno de los dos estreno su cuenta.
	m.marcar(t, false, CuentaID, ContactoID)
	for nombre, recibe := range map[string]ledger.Account{"contacto": contacto, "comercio": comercio} {
		if err := m.asentar(m.persona, recibe, "CRC", 1_000); err != nil {
			t.Fatalf("control, al %s: %v", nombre, err)
		}
	}
	m.marcar(t, true, CuentaID, ContactoID)

	m.apagar(t)

	m.marcar(t, false, CuentaID, ContactoID)
	crc, usd := m.saldo(t, m.persona, "CRC"), m.saldo(t, m.persona, "USD")
	for nombre, recibe := range map[string]ledger.Account{
		"contacto": contacto, "comercio": comercio, "cuenta de revision": {UserID: CuentaID},
	} {
		for _, moneda := range []string{"CRC", "USD"} {
			if err := m.asentar(m.persona, recibe, moneda, 1_000); !errors.Is(err, ledger.ErrCuentaCerrada) {
				t.Errorf("%s en %s: error = %v, se esperaba ErrCuentaCerrada", nombre, moneda, err)
			}
			// Y en el otro sentido: el dinero de prueba tampoco sale.
			if recibe.UserID == CuentaID {
				if err := m.asentar(CuentaID, ledger.Account{UserID: m.persona}, moneda, 1_000); !errors.Is(err, ledger.ErrCuentaCerrada) {
					t.Errorf("de la cuenta a una persona en %s: error = %v, se esperaba ErrCuentaCerrada", moneda, err)
				}
			}
		}
	}
	// Lo mismo por donde pagaria una persona.
	for nombre, err := range map[string]error{
		"SINPE al contacto":           m.enviar(m.persona, telefonoDeContacto, 1_000),
		"QR del comercio en colones":  m.pagarQR(m.persona, QRDelComercioCRC, 1_000),
		"QR del comercio en dolares":  m.pagarQR(m.persona, QRDelComercioUSD, 1_000),
		"QR personal del contacto":    m.pagarQR(m.persona, m.codigoPersonal(t, ContactoID), 1_000),
		"QR personal de quien revisa": m.pagarQR(m.persona, m.codigoPersonal(t, CuentaID), 1_000),
	} {
		if err == nil {
			t.Errorf("%s: el pago entro", nombre)
		}
	}
	if c, u := m.saldo(t, m.persona, "CRC"), m.saldo(t, m.persona, "USD"); c != crc || u != usd {
		t.Errorf("la persona paso de %d y %d a %d y %d", crc, usd, c, u)
	}
}

// ── Cerrar y reabrir ───────────────────────────────────────────────────────

// Al contacto y al comercio nadie les pago nunca, asi que en el libro no tienen
// cuenta: se crean ya cerradas. Si no, la primera se abriria sola.
func TestApagar_CierraElLibroYEncenderLoReabre(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	if n := len(m.cuentasDelLibro(t, true)); n != 2 {
		t.Fatalf("recien creada hay %d cuentas en el libro, se esperaban solo las 2 de quien revisa", n)
	}

	m.apagar(t)
	cerradas := m.exigirLibro(t, "apagada", true)
	m.apagar(t)
	if otra := m.exigirLibro(t, "apagada dos veces", true); !maps.Equal(cerradas, otra) {
		t.Errorf("apagar otra vez cambio cuando se cerraron: %v, antes %v", otra, cerradas)
	}

	for _, vez := range []string{"encendida", "encendida dos veces"} {
		if err := s.Aplicar(ctx); err != nil {
			t.Fatalf("%s: %v", vez, err)
		}
		m.exigirLibro(t, vez, false)
		m.exigirTotal(t, vez)
	}
	for nombre, err := range map[string]error{
		"entrar":                     m.entrar(usuarioDePrueba, contrasenaDePrueba),
		"SINPE al contacto":          m.enviar(CuentaID, telefonoDeContacto, 1_000),
		"QR del comercio en colones": m.pagarQR(CuentaID, QRDelComercioCRC, 1_000),
		"QR del comercio en dolares": m.pagarQR(CuentaID, QRDelComercioUSD, 1_000),
	} {
		if err != nil {
			t.Errorf("%s: %v", nombre, err)
		}
	}
	m.exigirTotal(t, "usada otra vez")
}

// Las cuentas del libro de los demas quedan igual, tambien las de quien elimino
// su cuenta, que ya estaban cerradas y no se pueden reabrir.
func TestApagarYEncender_NoTocanElLibroDeNadieMas(t *testing.T) {
	m, s := encendido(t)
	m.personaQueSeFue(t)
	datos := m.comercioDePersona(t)
	if err := m.pagarQR(m.persona, datos, 1_000); err != nil {
		t.Fatal(err)
	}
	antes := m.cuentasDelLibro(t, false)
	abiertas, cerradas := 0, 0
	for _, cerradaEn := range antes {
		if cerradaEn == "" {
			abiertas++
		} else {
			cerradas++
		}
	}
	// Dos personas en dos monedas y un comercio en colones; y las cuatro de quien
	// se fue: la suya y la de su comercio, en las dos monedas.
	if abiertas != 5 || cerradas != 4 {
		t.Fatalf("la prueba partio con %d abiertas y %d cerradas: %v", abiertas, cerradas, antes)
	}

	for range 2 {
		m.apagar(t)
		if ahora := m.cuentasDelLibro(t, false); !maps.Equal(antes, ahora) {
			t.Errorf("apagar cambio las de otros: %v, antes %v", ahora, antes)
		}
		if err := s.Aplicar(context.Background()); err != nil {
			t.Fatal(err)
		}
		if ahora := m.cuentasDelLibro(t, false); !maps.Equal(antes, ahora) {
			t.Errorf("encender cambio las de otros: %v, antes %v", ahora, antes)
		}
	}
}

// El id solo no alcanza: tambien hace falta la marca.
func TestApagar_SinLaMarcaNoToca(t *testing.T) {
	m, s := encendido(t)
	m.marcar(t, false, ContactoID)

	m.apagar(t)
	hay := m.cuentasDelLibro(t, true)
	if len(hay) != 2 || hay["USER:"+CuentaID+":CRC"] == "" || hay["USER:"+CuentaID+":USD"] == "" {
		t.Errorf("al apagar quedaron %v, se esperaban solo las 2 de quien revisa, cerradas", hay)
	}
	m.ejecutar(t, `
		INSERT INTO ledger_accounts (code, type, user_id, currency, normal_balance, closed_at)
		VALUES ('USER:' || $1::text || ':CRC', 'user_wallet', $1::uuid, 'CRC', 'credit', NOW())`, ContactoID)
	if err := s.Aplicar(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hay := m.cuentasDelLibro(t, true); hay["USER:"+ContactoID+":CRC"] == "" {
		t.Error("al encender se reabrio una cuenta sin la marca")
	}
}

// ── A medias ───────────────────────────────────────────────────────────────

func TestApagarYEncender_UnFalloAMitadLoArreglaElSiguiente(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	apagado := m.servicio("", "")
	const ultima = "MERCHANT:" + ComercioID + ":USD"

	arreglar := m.romper(t, `closed_at IS NULL OR code <> '`+ultima+`'`)
	if err := apagado.Aplicar(ctx); err == nil {
		t.Error("no se pudo cerrar una cuenta y apagar dijo que si")
	}
	for codigo, cerradaEn := range m.cuentasDelLibro(t, true) {
		if cerradaEn != "" {
			t.Errorf("quedo a medias: %s cerrada", codigo)
		}
	}
	// La entrada se cierra igual.
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); !errors.Is(err, auth.ErrAccountBlocked) {
		t.Errorf("entrar: error = %v, se esperaba ErrAccountBlocked", err)
	}
	arreglar()
	m.apagar(t)
	m.exigirLibro(t, "apagada al segundo intento", true)

	arreglar = m.romper(t, `closed_at IS NOT NULL OR code <> '`+ultima+`'`)
	if err := s.Aplicar(ctx); err == nil {
		t.Error("no se pudo reabrir una cuenta y encender dijo que si")
	}
	m.exigirLibro(t, "encender fallo", true)
	arreglar()
	if err := s.Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	m.exigirLibro(t, "encendida al segundo intento", false)
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
		t.Errorf("entrar: %v", err)
	}

	// Y si quedaran mezcladas por cualquier otra razon, tambien se arreglan.
	m.ejecutar(t, `UPDATE ledger_accounts SET closed_at = NOW() WHERE code = $1`, ultima)
	if err := s.Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	m.exigirLibro(t, "encendida con una cerrada", false)
	m.apagar(t)
	m.ejecutar(t, `UPDATE ledger_accounts SET closed_at = NULL WHERE code = $1`, ultima)
	m.apagar(t)
	m.exigirLibro(t, "apagada con una abierta", true)
}

// ── Con la cuenta en proceso de eliminacion ────────────────────────────────

func TestApagarConUnaEliminacionEnCurso(t *testing.T) {
	for nombre, desbloqueada := range map[string]bool{
		"apagar y encender": false,
		// El panel la desbloquea con la configuracion apagada: vuelve a estar en
		// proceso de eliminacion, que es cuando la reposicion la reactivaria.
		"desbloqueada desde el panel": true,
	} {
		t.Run(nombre, func(t *testing.T) {
			m, s := encendido(t)
			ctx := context.Background()
			m.pedirEliminacion(t)
			m.apagar(t)
			m.exigirLibro(t, "apagada", true)

			if desbloqueada {
				if _, err := m.opciones.Sesiones.UnblockUser(ctx, CuentaID); err != nil {
					t.Fatal(err)
				}
			}
			// La reposicion no reabre nada, ni la de esta instancia ni la de una
			// que todavia tenga la configuracion encendida.
			for quien, repone := range map[string]*Service{"apagada": m.servicio("", ""), "encendida": s} {
				if ok, err := repone.Reponer(ctx); ok || err != nil {
					t.Errorf("Reponer con la configuracion %s = %v, %v", quien, ok, err)
				}
			}
			m.exigirLibro(t, "despues de reponer", true)
			if n := m.uno(t, `SELECT COUNT(*) FROM users WHERE id = $1 AND deletion_requested_at IS NOT NULL`, CuentaID); n != 1 {
				t.Error("la reposicion cancelo la eliminacion con la cuenta apagada")
			}

			if err := s.Aplicar(ctx); err != nil {
				t.Fatalf("encender: %v", err)
			}
			m.exigirLibro(t, "encendida", false)
			if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
				t.Errorf("entrar: %v", err)
			}
			if n := m.uno(t, `SELECT COUNT(*) FROM users WHERE id = $1 AND status = 'active' AND deletion_requested_at IS NULL`, CuentaID); n != 1 {
				t.Error("la eliminacion sigue en curso")
			}
			if ok, err := s.Reponer(ctx); !ok || err != nil {
				t.Fatalf("Reponer = %v, %v", ok, err)
			}
			if err := m.enviar(CuentaID, telefonoDeContacto, objetivoCRC); err != nil {
				t.Errorf("enviar todo lo que tenia: %v", err)
			}
			m.exigirTotal(t, "usada otra vez")
		})
	}
}

// Un reinicio con la cuenta ENCENDIDA no le deshace la eliminacion a quien la
// esta probando: eso lo hace la reposicion cuando ya no hay nadie.
func TestReiniciar_NoDeshaceLaEliminacionEnCurso(t *testing.T) {
	m, s := encendido(t)
	m.pedirEliminacion(t)
	if err := s.Aplicar(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM users WHERE id = $1 AND status = 'pending_deletion'`, CuentaID); n != 1 {
		t.Error("el reinicio cancelo la eliminacion")
	}
	if hay := m.cuentasDelLibro(t, true); hay["USER:"+CuentaID+":CRC"] == "" || hay["USER:"+CuentaID+":USD"] == "" {
		t.Errorf("el reinicio reabrio las cuentas de una eliminacion en curso: %v", hay)
	}
}

// Bloqueada desde el panel, apagada y vuelta a encender: el bloqueo del panel
// sigue, y el dia que lo quiten la cuenta sirve.
func TestBloqueoManual_ElLibroSigueLaConfiguracion(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	if _, _, err := m.opciones.Sesiones.BlockUserAndRevokeSessions(ctx, CuentaID, "uso raro", ""); err != nil {
		t.Fatal(err)
	}
	m.apagar(t)
	m.exigirLibro(t, "bloqueada y apagada", true)
	if err := s.Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	m.exigirLibro(t, "bloqueada y encendida", false)
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); !errors.Is(err, auth.ErrAccountBlocked) {
		t.Errorf("encender quito el bloqueo del panel: %v", err)
	}
	if _, err := m.opciones.Sesiones.UnblockUser(ctx, CuentaID); err != nil {
		t.Fatal(err)
	}
	if err := m.enviar(CuentaID, telefonoDeContacto, 1_000); err != nil {
		t.Errorf("desbloqueada desde el panel: %v", err)
	}
}

// ── Con dinero fuera de las billeteras ─────────────────────────────────────

const sqlAcuerdosAbiertos = `SELECT COUNT(*) FROM escrow_agreements WHERE status IN ('pending', 'funded', 'disputed')`

// guardarAfuera deja dinero en un acuerdo fondeado, en uno disputado y en una
// meta, y un acuerdo sin fondear.
func (m *montaje) guardarAfuera(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	var acuerdos []*escrow.Agreement
	for range 3 {
		a, err := m.acordar(CuentaID, ContactoID, "CRC", 100_000)
		if err != nil {
			t.Fatal(err)
		}
		acuerdos = append(acuerdos, a)
	}
	for _, a := range acuerdos[1:] {
		if _, err := m.acuerdos.Fund(ctx, CuentaID, a.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.acuerdos.Dispute(ctx, CuentaID, acuerdos[2].ID, "item not as described"); err != nil {
		t.Fatal(err)
	}
	g, err := m.ahorros.Create(ctx, CuentaID, &savings.CreateGoalRequest{Name: "Trip", TargetMinor: 500_000, Currency: "CRC"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.ahorros.Deposit(ctx, CuentaID, g.ID, 50_000, ""); err != nil {
		t.Fatal(err)
	}
}

// Un acuerdo que venciera con las cuentas cerradas no se podria liquidar, y el
// barrido de escrow lo intentaria cada minuto, anotando el fallo cada vez en la
// auditoria. Por eso se devuelve antes de cerrar.
func TestApagar_DevuelveLoRetenidoAntesDeCerrar(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	m.guardarAfuera(t)

	m.apagar(t)
	m.exigirLibro(t, "apagada", true)
	if n := m.uno(t, sqlAcuerdosAbiertos); n != 0 {
		t.Errorf("quedaron %d acuerdos abiertos", n)
	}
	if n := m.deLaCuenta(t, "SYSTEM:ESCROW:CRC"); n != 0 {
		t.Errorf("quedaron %d retenidos", n)
	}
	m.exigirTotal(t, "apagada")

	if err := s.Aplicar(ctx); err != nil {
		t.Fatalf("encender con dinero en ahorros: %v", err)
	}
	if ok, err := s.Reponer(ctx); !ok || err != nil {
		t.Fatalf("Reponer = %v, %v", ok, err)
	}
	if n := m.saldo(t, CuentaID, "CRC"); n != objetivoCRC {
		t.Errorf("quedo con %d colones, se esperaban %d", n, objetivoCRC)
	}
	m.exigirTotal(t, "repuesta")
}

// Si algo quedo retenido con las cuentas ya cerradas (un fondeo que entro justo
// en el medio), apagar no se traba y encender lo recupera.
func TestEncender_RecuperaLoQueQuedoRetenido(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	m.apagar(t)
	if err := s.Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	m.guardarAfuera(t)
	if _, _, err := m.opciones.Sesiones.BlockUserAndRevokeSessions(ctx, CuentaID, motivoApagada, ""); err != nil {
		t.Fatal(err)
	}
	m.ejecutar(t, `UPDATE ledger_accounts SET closed_at = NOW() WHERE code = ANY($1)`, codigosDelCircuito)

	m.apagar(t)
	m.exigirLibro(t, "apagada", true)
	if err := s.Aplicar(ctx); err != nil {
		t.Fatalf("encender con dinero retenido: %v", err)
	}
	m.exigirLibro(t, "encendida", false)
	m.exigirTotal(t, "encendida")
	if ok, err := s.Reponer(ctx); !ok || err != nil {
		t.Fatalf("Reponer = %v, %v", ok, err)
	}
	if n := m.saldo(t, CuentaID, "CRC"); n != objetivoCRC {
		t.Errorf("quedo con %d colones, se esperaban %d", n, objetivoCRC)
	}
	if n := m.uno(t, sqlAcuerdosAbiertos); n != 0 {
		t.Errorf("quedaron %d acuerdos abiertos", n)
	}
	m.exigirTotal(t, "repuesta")
}

// Apagada antes de llegar a emitir el dinero: al encender hay que reabrir
// primero, porque a una cuenta cerrada no le entra.
func TestEncender_ReabreAntesDeEmitir(t *testing.T) {
	m := montar(t)
	ctx := context.Background()
	s := m.servicio(usuarioDePrueba, contrasenaDePrueba)
	arreglar := m.romper(t, `code <> 'USER:`+CuentaID+`:CRC'`)
	if err := s.Aplicar(ctx); err == nil {
		t.Fatal("la prueba esperaba que la emision fallara")
	}
	arreglar()
	m.apagar(t)
	m.exigirLibro(t, "apagada sin haber emitido", true)
	if err := s.Aplicar(ctx); err != nil {
		t.Fatalf("encender: %v", err)
	}
	m.exigirTotal(t, "encendida")
}
