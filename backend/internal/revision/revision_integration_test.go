package revision

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kiramopay/backend/internal/accountdeletion"
	"github.com/kiramopay/backend/internal/auth"
	"github.com/kiramopay/backend/internal/cluster"
	"github.com/kiramopay/backend/internal/escrow"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/loyalty"
	"github.com/kiramopay/backend/internal/mfa"
	"github.com/kiramopay/backend/internal/payout"
	"github.com/kiramopay/backend/internal/qrpayment"
	"github.com/kiramopay/backend/internal/savings"
	"github.com/kiramopay/backend/internal/sinpe"
	"github.com/kiramopay/backend/internal/splitpay"
	"github.com/kiramopay/backend/internal/testutil"
	"github.com/kiramopay/backend/internal/transaction"
	"github.com/kiramopay/backend/internal/transparency"
	"github.com/kiramopay/backend/internal/user"
	"github.com/kiramopay/backend/internal/wallet"
	jwtpkg "github.com/kiramopay/backend/pkg/jwt"
	"github.com/kiramopay/backend/pkg/validator"
)

const (
	telefonoDePersona = "+50688885678" // testutil.SeedTestUser2
	objetivoCRC       = int64(8_000_000)
	objetivoUSD       = int64(10_000)
)

// montaje son los servicios de verdad, cableados como en cmd/api, con dos
// personas comunes al lado. El segundo factor esta ENCENDIDO: si algun camino de
// quien revisa lo pidiera, estas pruebas fallarian.
type montaje struct {
	pool     *pgxpool.Pool
	libro    *ledger.Engine
	tx       *transaction.Service
	auth     *auth.Service
	users    *user.Service
	sinpe    *sinpe.Service
	qr       *qrpayment.Service
	split    *splitpay.Service
	acuerdos *escrow.Service
	retiros  *payout.Service
	ahorros  *savings.Service
	elimina  *accountdeletion.Service
	opciones Options

	persona, otra string
}

func montar(t *testing.T) *montaje {
	t.Helper()
	pool := testutil.TestDB(t)
	log := slog.New(slog.DiscardHandler)
	m := &montaje{pool: pool, libro: ledger.NewEngine(pool, log)}
	m.persona = testutil.SeedTestUser(t, pool, "702650930", "dummy")
	m.otra = testutil.SeedTestUser2(t, pool)

	reja := mfa.NewService(pool, nil)
	userRepo, walletRepo := user.NewRepository(pool), wallet.NewRepository(pool)
	authRepo := auth.NewRepository(pool, nil)
	m.users = user.NewService(userRepo)
	m.tx = transaction.NewService(transaction.NewRepository(pool), walletRepo, m.libro, &transaction.Options{MFA: reja})
	m.sinpe = sinpe.NewService(sinpe.NewRepository(pool), m.tx, walletRepo, userRepo, nil)
	m.qr = qrpayment.NewService(qrpayment.NewRepository(pool), m.tx, userRepo, nil)
	m.split = splitpay.NewService(splitpay.NewRepository(pool), m.tx, userRepo)
	m.acuerdos = escrow.NewService(escrow.NewRepository(pool), m.libro, &escrow.Options{MFA: reja, History: m.tx})
	rieles := payout.NewRegistry()
	if err := rieles.Register(payout.NewMockRail()); err != nil {
		t.Fatal(err)
	}
	m.retiros = payout.NewService(payout.NewRepository(pool), m.libro, rieles, &payout.Options{MFA: reja, History: m.tx})
	m.ahorros = savings.NewService(savings.NewRepository(pool), m.libro, m.tx)
	m.elimina = accountdeletion.NewService(pool, userRepo, &accountdeletion.Options{Marcas: authRepo, Logger: log})
	jwt := jwtpkg.NewManager("secreto-de-pruebas-que-no-sale-de-aqui", 15*time.Minute, 7*24*time.Hour)
	m.auth = auth.NewService(authRepo, userRepo, walletRepo, jwt, nil)
	m.auth.SetCuentasPorEliminar(m.elimina)
	m.opciones = Options{
		Libro: m.libro, Sesiones: authRepo, Eliminacion: m.elimina, Ahorros: m.ahorros,
		Acuerdos: m.acuerdos, Historial: m.tx, Logger: log,
	}
	return m
}

func (m *montaje) servicio(usuario, contrasena string) *Service {
	s := NewService(m.pool, Config{Usuario: usuario, Contrasena: contrasena}, m.opciones)
	s.inactividad = 0
	return s
}

// encendido es lo normal: la cuenta creada y con su dinero.
func encendido(t *testing.T) (*montaje, *Service) {
	t.Helper()
	m := montar(t)
	s := m.servicio(usuarioDePrueba, contrasenaDePrueba)
	if err := s.Aplicar(context.Background()); err != nil {
		t.Fatalf("encender: %v", err)
	}
	return m, s
}

func (m *montaje) entrar(usuario, contrasena string) error {
	_, err := m.auth.Login(context.Background(),
		&auth.LoginRequest{Identifier: usuario, Password: contrasena}, auth.LoginContext{IPAddress: "127.0.0.1"})
	return err
}

func (m *montaje) uno(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := m.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (m *montaje) saldo(t *testing.T, userID, moneda string) int64 {
	t.Helper()
	return m.uno(t, `SELECT CASE $2 WHEN 'USD' THEN balance_usd ELSE balance_crc END FROM wallets WHERE user_id = $1`, userID, moneda)
}

// deLaCuenta es el saldo de una cuenta del libro, a favor de su dueno.
func (m *montaje) deLaCuenta(t *testing.T, codigo string) int64 {
	t.Helper()
	return m.uno(t, `
		SELECT COALESCE(SUM(CASE je.direction WHEN 'credit' THEN je.amount_minor ELSE -je.amount_minor END), 0)::bigint
		  FROM journal_entries je JOIN ledger_accounts la ON la.id = je.account_id WHERE la.code = $1`, codigo)
}

// exigirTotal comprueba que en el circuito hay exactamente lo emitido: ni salio
// ni entro nada. Las custodias solo tienen dinero de prueba en estas pruebas.
func (m *montaje) exigirTotal(t *testing.T, cuando string) {
	t.Helper()
	for moneda, quiere := range map[string]int64{"CRC": objetivoCRC, "USD": objetivoUSD} {
		comercio, err := m.libro.MerchantBalance(context.Background(), ComercioID, moneda)
		if err != nil {
			t.Fatal(err)
		}
		total := m.saldo(t, CuentaID, moneda) + m.saldo(t, ContactoID, moneda) + comercio +
			m.deLaCuenta(t, "SYSTEM:ESCROW:"+moneda) + m.deLaCuenta(t, "SYSTEM:SAVINGS:"+moneda)
		if total != quiere {
			t.Errorf("%s: en el circuito hay %d %s, se esperaba %d", cuando, total, moneda, quiere)
		}
		if emitido := -m.deLaCuenta(t, "SYSTEM:REVIEW:"+moneda); emitido != quiere {
			t.Errorf("%s: se emitieron %d %s, se esperaba %d", cuando, emitido, moneda, quiere)
		}
	}
}

// ── Encender, apagar y cambiar la contrasena ───────────────────────────────

func TestEncender_CreaLaCuentaYEntraConSuContrasena(t *testing.T) {
	m, s := encendido(t)

	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
		t.Fatalf("entrar con el usuario y la contrasena: %v", err)
	}
	if err := m.entrar(usuarioDePrueba, "Otra-Contrasena-9"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("con otra contrasena: error = %v, se esperaba ErrInvalidCredentials", err)
	}
	if err := m.entrar(usuarioDePrueba, ""); err == nil {
		t.Fatal("entro sin contrasena")
	}
	m.exigirTotal(t, "recien creada")
	if n := m.uno(t, `SELECT COUNT(*) FROM transactions WHERE user_id = $1 AND type = 'deposit' AND status = 'completed'`, CuentaID); n != 2 {
		t.Errorf("el historial muestra %d depositos, se esperaban 2 (colones y dolares)", n)
	}

	// Otro arranque no repite nada: ni cuentas, ni dinero, ni sesiones cerradas.
	if err := s.Aplicar(context.Background()); err != nil {
		t.Fatalf("segundo arranque: %v", err)
	}
	m.exigirTotal(t, "despues del segundo arranque")
	if n := m.uno(t, `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, CuentaID); n == 0 {
		t.Error("un arranque sin cambios le cerro la sesion a quien revisa")
	}
}

func TestApagar_NoEntraYSeCierranSusSesiones(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
		t.Fatal(err)
	}

	// Alcanza con borrar cualquiera de las dos variables.
	for nombre, apagado := range map[string]*Service{
		"sin contrasena": m.servicio(usuarioDePrueba, ""),
		"sin usuario":    m.servicio("", contrasenaDePrueba),
		"sin ninguna":    m.servicio("", ""),
		"mal escrita":    m.servicio(usuarioDePrueba, "corta"),
	} {
		if err := apagado.Aplicar(ctx); err != nil {
			t.Fatalf("%s: %v", nombre, err)
		}
		if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); !errors.Is(err, auth.ErrAccountBlocked) {
			t.Errorf("%s: error = %v, se esperaba ErrAccountBlocked", nombre, err)
		}
		if n := m.uno(t, `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, CuentaID); n != 0 {
			t.Errorf("%s: quedaron %d sesiones abiertas", nombre, n)
		}
		if err := s.Aplicar(ctx); err != nil {
			t.Fatalf("volver a encender: %v", err)
		}
		if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
			t.Fatalf("despues de volver a encenderla: %v", err)
		}
	}
	m.exigirTotal(t, "despues de apagar y encender")
}

func TestApagar_SinCuentaNoCreaNada(t *testing.T) {
	m := montar(t)
	if err := m.servicio("", "").Aplicar(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM users WHERE cuenta_revision`); n != 0 {
		t.Fatalf("se crearon %d cuentas sin configurarlas", n)
	}
	if ok, err := m.servicio("", "").Reponer(context.Background()); ok || err != nil {
		t.Fatalf("Reponer sin cuenta = %v, %v", ok, err)
	}
}

func TestBloqueoManual_NoSeQuitaAlArrancar(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	if _, _, err := m.opciones.Sesiones.BlockUserAndRevokeSessions(ctx, CuentaID, "uso raro", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); !errors.Is(err, auth.ErrAccountBlocked) {
		t.Fatalf("un reinicio quito el bloqueo de operaciones: %v", err)
	}
}

func TestCambiarLosValores_CierraLoAnterior(t *testing.T) {
	m, _ := encendido(t)
	ctx := context.Background()
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
		t.Fatal(err)
	}
	const nuevoUsuario, nueva = "revisor.nuevo", "Otra-De-Pruebas-2"
	if err := m.servicio(nuevoUsuario, nueva).Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, CuentaID); n != 0 {
		t.Errorf("con la contrasena cambiada quedaron %d sesiones abiertas", n)
	}
	if err := m.entrar(nuevoUsuario, contrasenaDePrueba); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("la contrasena vieja: error = %v", err)
	}
	if err := m.entrar(usuarioDePrueba, nueva); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("el usuario viejo: error = %v", err)
	}
	if err := m.entrar(nuevoUsuario, nueva); err != nil {
		t.Errorf("los valores nuevos: %v", err)
	}
	m.exigirTotal(t, "despues de cambiar los valores")
}

// El nombre de otra persona en la variable no toca la cuenta de esa persona.
func TestUsuarioDeOtraPersona_NoSeToca(t *testing.T) {
	m := montar(t)
	ctx := context.Background()
	if _, err := m.pool.Exec(ctx, `UPDATE users SET username = 'mariana' WHERE id = $1`, m.persona); err != nil {
		t.Fatal(err)
	}
	if err := m.servicio("mariana", contrasenaDePrueba).Aplicar(ctx); err != nil {
		t.Fatalf("un nombre ocupado no es un fallo del arranque: %v", err)
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM users WHERE cuenta_revision`); n != 0 {
		t.Errorf("quedaron %d cuentas de revision a medias", n)
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM users WHERE id = $1 AND username = 'mariana' AND password_hash = 'dummy' AND status = 'active'`, m.persona); n != 1 {
		t.Error("cambio la cuenta de la persona que tenia ese nombre")
	}

	// Y con la cuenta ya creada, cambiarle el nombre por uno ocupado la apaga.
	if err := m.servicio(usuarioDePrueba, contrasenaDePrueba).Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.servicio("mariana", contrasenaDePrueba).Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); !errors.Is(err, auth.ErrAccountBlocked) {
		t.Errorf("error = %v, se esperaba la cuenta apagada", err)
	}
}

// El telefono del contacto se lee en el repo: si alguien se registra antes con
// el, la cuenta se crea igual, con otro.
func TestTelefonoDelContactoOcupado_SeCreaConOtro(t *testing.T) {
	m := montar(t)
	ctx := context.Background()
	if _, err := m.pool.Exec(ctx, `
		UPDATE users SET phone_enc = fn_pii_encrypt($2), phone_hash = fn_pii_hmac($2) WHERE id = $1`,
		m.persona, telefonoDeContacto); err != nil {
		t.Fatal(err)
	}
	if err := m.servicio(usuarioDePrueba, contrasenaDePrueba).Aplicar(ctx); err != nil {
		t.Fatalf("encender: %v", err)
	}
	var otro string
	if err := m.pool.QueryRow(ctx, `SELECT phone FROM sinpe_contacts WHERE user_id = $1`, CuentaID).Scan(&otro); err != nil {
		t.Fatal(err)
	}
	if otro == telefonoDeContacto || validator.ValidatePhone(otro) != nil {
		t.Fatalf("el contacto quedo guardado con %q", otro)
	}
	if err := m.enviar(CuentaID, otro, 1_000); err != nil {
		t.Errorf("SINPE al contacto con el otro telefono: %v", err)
	}
	if err := m.enviar(CuentaID, telefonoDeContacto, 1_000); !errors.Is(err, ledger.ErrCircuitoDeRevision) {
		t.Errorf("a quien tiene ese telefono: error = %v", err)
	}
}

// Una instancia que se esta yendo puede tener el turno mientras repone. La que
// arranca lo espera: si se fuera sin aplicar, atenderia con la cuenta encendida.
func TestAplicarConTurno_EsperaALaOtraInstancia(t *testing.T) {
	m, _ := encendido(t)
	ctx, cancelar := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelar()

	tomado, soltar, listo := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := cluster.TryRunExclusive(ctx, m.pool, cluster.KeyReviewAccount, func(context.Context) error {
			close(tomado)
			<-soltar
			return nil
		})
		listo <- err
	}()
	<-tomado
	time.AfterFunc(700*time.Millisecond, func() { close(soltar) })

	aplicada, err := m.servicio("", "").AplicarConTurno(ctx)
	if err != nil || !aplicada {
		t.Fatalf("aplicada = %v, error = %v", aplicada, err)
	}
	if err := <-listo; err != nil {
		t.Fatal(err)
	}
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); !errors.Is(err, auth.ErrAccountBlocked) {
		t.Errorf("error = %v, se esperaba la cuenta apagada", err)
	}
}

// ── El dinero ──────────────────────────────────────────────────────────────

func (m *montaje) enviar(paga, telefono string, monto int64) error {
	_, err := m.sinpe.Send(context.Background(), paga, &sinpe.SendRequest{Phone: telefono, Amount: monto}, "127.0.0.1")
	return err
}

func (m *montaje) pagarQR(paga, datos string, monto int64) error {
	_, err := m.qr.ScanAndPay(context.Background(), paga, &qrpayment.ScanQRPaymentRequest{QRData: datos, Amount: monto})
	return err
}

func (m *montaje) dividir(creador, telefono string) (string, error) {
	g, _, err := m.split.CreateSplit(context.Background(), creador, &splitpay.CreateSplitRequest{
		Title: "Lunch", TotalAmount: 20_000, Currency: "CRC", SplitType: "equal",
		Participants: []splitpay.ParticipantReq{{UserPhone: telefono}},
	})
	if err != nil {
		return "", err
	}
	return g.ID, nil
}

func (m *montaje) acordar(comprador, vendedor, moneda string, monto int64) (*escrow.Agreement, error) {
	return m.acuerdos.Create(context.Background(), comprador, &escrow.CreateRequest{
		SellerID: vendedor, AmountMinor: monto, Currency: moneda, Description: "used bicycle",
	})
}

// comercioDePersona es un comercio comun, aprobado y con su QR fijo.
func (m *montaje) comercioDePersona(t *testing.T) string {
	t.Helper()
	const id, datos = "00000000-0000-0000-0000-0000000000c1", "KP:merchant_dynamic:000000c2:0:CRC:iabcabcabcabcabcabcabcabc"
	if _, err := m.pool.Exec(context.Background(), `
		INSERT INTO qr_merchants (id, user_id, name, category, qr_code, verification_status)
		VALUES ($1, $2, 'Soda Central', 'restaurant', 'MRC-soda', 'verified')`, id, m.otra); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pool.Exec(context.Background(), `
		INSERT INTO qr_payment_codes (creator_id, type, currency, merchant_id, qr_data, status)
		VALUES ($1, 'merchant_dynamic', 'CRC', $2, $3, 'active')`, m.otra, id, datos); err != nil {
		t.Fatal(err)
	}
	return datos
}

func (m *montaje) codigoPersonal(t *testing.T, userID string) string {
	t.Helper()
	c, err := m.qr.GetOrCreateMyCode(context.Background(), userID, "CRC")
	if err != nil {
		t.Fatalf("codigo personal: %v", err)
	}
	return c.QRData
}

// Quien revisa puede probar todo lo que mueve dinero, y con el segundo factor
// encendido ninguna de estas operaciones se lo pide.
func TestDentroDelCircuito_TodoFunciona(t *testing.T) {
	m, _ := encendido(t)
	ctx := context.Background()

	if err := m.enviar(CuentaID, telefonoDeContacto, 1_500_000); err != nil {
		t.Errorf("SINPE al contacto: %v", err)
	}
	m.exigirTotal(t, "SINPE")
	if err := m.pagarQR(CuentaID, m.codigoPersonal(t, ContactoID), 200_000); err != nil {
		t.Errorf("QR personal del contacto: %v", err)
	}
	m.exigirTotal(t, "QR personal")
	if err := m.pagarQR(CuentaID, QRDelComercioCRC, 1_000_000); err != nil {
		t.Errorf("QR del comercio en colones: %v", err)
	}
	if err := m.pagarQR(CuentaID, QRDelComercioUSD, 2_500); err != nil {
		t.Errorf("QR del comercio en dolares: %v", err)
	}
	// Sin comision: si la hubiera, saldria del circuito.
	if n, _ := m.libro.MerchantBalance(ctx, ComercioID, "CRC"); n != 1_000_000 {
		t.Errorf("al comercio le llegaron %d, se esperaba el pago entero", n)
	}
	m.exigirTotal(t, "QR del comercio")

	if _, err := m.dividir(CuentaID, telefonoDeContacto); err != nil {
		t.Errorf("dividir con el contacto: %v", err)
	}
	// Quien revisa paga la cuota de una division que creo el contacto.
	if err := m.pagarCuotaDe(ctx, ContactoID, CuentaID); err != nil {
		t.Errorf("pagar una cuota: %v", err)
	}
	m.exigirTotal(t, "dividir")

	a, err := m.acordar(CuentaID, ContactoID, "CRC", 500_000)
	if err != nil {
		t.Fatalf("crear el acuerdo: %v", err)
	}
	if _, err := m.acuerdos.Fund(ctx, CuentaID, a.ID); err != nil {
		t.Errorf("fondear el acuerdo: %v", err)
	}
	m.exigirTotal(t, "acuerdo fondeado")
	if _, err := m.acuerdos.Release(ctx, CuentaID, a.ID); err != nil {
		t.Errorf("liberar el acuerdo: %v", err)
	}
	m.exigirTotal(t, "acuerdo liberado")

	meta, err := m.ahorros.Create(ctx, CuentaID, &savings.CreateGoalRequest{Name: "Trip", TargetMinor: 500_000, Currency: "CRC"})
	if err != nil {
		t.Fatalf("crear la meta: %v", err)
	}
	if _, _, err := m.ahorros.Deposit(ctx, CuentaID, meta.ID, 300_000, ""); err != nil {
		t.Errorf("ahorrar: %v", err)
	}
	m.exigirTotal(t, "ahorro")
}

func (m *montaje) pagarCuotaDe(ctx context.Context, creador, paga string) error {
	var telefono string
	if err := m.pool.QueryRow(ctx, `SELECT fn_pii_decrypt(phone_enc) FROM users WHERE id = $1`, paga).Scan(&telefono); err != nil {
		return err
	}
	id, err := m.dividir(creador, telefono)
	if err != nil {
		return err
	}
	return m.split.PayShare(ctx, paga, id)
}

// Ningun camino saca el dinero de prueba hacia una persona o un comercio de
// verdad, ni hacia afuera del sistema.
func TestDelCircuitoNoSaleNada(t *testing.T) {
	m, _ := encendido(t)
	ctx := context.Background()
	personas := map[string]int64{m.persona: m.saldo(t, m.persona, "CRC"), m.otra: m.saldo(t, m.otra, "CRC")}
	// Con saldo: si no, al contacto lo frenaria eso y no el candado.
	if err := m.enviar(CuentaID, telefonoDeContacto, 5_000); err != nil {
		t.Fatal(err)
	}

	intentos := map[string]error{
		"SINPE a una persona":              m.enviar(CuentaID, telefonoDePersona, 1_000),
		"SINPE del contacto a una persona": m.enviar(ContactoID, telefonoDePersona, 1_000),
		"QR personal de una persona":       m.pagarQR(CuentaID, m.codigoPersonal(t, m.otra), 1_000),
		"QR de un comercio":                m.pagarQR(CuentaID, m.comercioDePersona(t), 1_000),
	}
	_, intentos["dividir con una persona"] = m.dividir(CuentaID, telefonoDePersona)
	_, intentos["acuerdo con una persona"] = m.acordar(CuentaID, m.otra, "CRC", 1_000)
	_, intentos["retiro a un banco"] = m.retiros.Create(ctx, CuentaID, &payout.CreateRequest{
		Rail: payout.NewMockRail().Name(), AmountMinor: 1_000, Currency: "CRC", IdempotencyKey: "retiro-1",
		Destination: payout.Destination{Type: "bank_account", Account: "CR05015202001026284066", Name: "Alguien"},
	})
	_, _, intentos["pago de un servicio"] = m.tx.CrearOReconocer(ctx, CuentaID, &transaction.CreateTransactionRequest{
		Type: transaction.TypeBillPayment, Amount: 1_000, Currency: "CRC", CounterpartyType: "service",
		CounterpartyName: "ICE", IdempotencyKey: "servicio-1", Internal: true,
	})
	_, intentos["asiento directo a una persona"] = m.libro.Post(ctx, &ledger.Posting{
		Description: "x", CreatedBy: CuentaID, Entries: []ledger.Entry{
			{Account: ledger.Account{UserID: CuentaID}, Side: ledger.Debit, AmountMinor: 1_000, Currency: "CRC"},
			{Account: ledger.Account{UserID: m.persona}, Side: ledger.Credit, AmountMinor: 1_000, Currency: "CRC"},
		}})
	for nombre, err := range intentos {
		if !errors.Is(err, ledger.ErrCircuitoDeRevision) {
			t.Errorf("%s: error = %v, se esperaba ErrCircuitoDeRevision", nombre, err)
		}
	}
	for id, antes := range personas {
		if ahora := m.saldo(t, id, "CRC"); ahora != antes {
			t.Errorf("la cuenta de una persona paso de %d a %d", antes, ahora)
		}
	}
	for tabla, sql := range map[string]string{
		"acuerdos":   `SELECT COUNT(*) FROM escrow_agreements`,
		"divisiones": `SELECT COUNT(*) FROM split_groups`,
		"retiros":    `SELECT COUNT(*) FROM payouts`,
	} {
		if n := m.uno(t, sql); n != 0 {
			t.Errorf("los rechazos dejaron %d filas de %s", n, tabla)
		}
	}
	m.exigirTotal(t, "despues de los intentos")
}

// Y al reves: una persona no puede perder su dinero en una cuenta de prueba. No
// se le dice cual es: para ella es una cuenta que no recibe.
func TestAlCircuitoNoEntraNada(t *testing.T) {
	m, _ := encendido(t)
	antes := m.saldo(t, m.persona, "CRC")

	_, alDividir := m.dividir(m.persona, telefonoDeContacto)
	_, alAcordar := m.acordar(m.persona, ContactoID, "CRC", 1_000)
	// El motivo exacto: con "algun error" alcanzaria con que a la persona le
	// faltara saldo. El telefono de la cuenta sirve para entrar, asi que por
	// numero la respuesta es la de uno sin cuenta.
	for nombre, c := range map[string]struct{ err, quiere error }{
		"SINPE al contacto":         {m.enviar(m.persona, telefonoDeContacto, 1_000), sinpe.ErrRecipientNotUser},
		"QR personal del contacto":  {m.pagarQR(m.persona, m.codigoPersonal(t, ContactoID), 1_000), ledger.ErrCuentaCerrada},
		"QR personal de la cuenta":  {m.pagarQR(m.persona, m.codigoPersonal(t, CuentaID), 1_000), ledger.ErrCuentaCerrada},
		"QR del comercio de prueba": {m.pagarQR(m.persona, QRDelComercioCRC, 1_000), ledger.ErrCuentaCerrada},
		"dividir con el contacto":   {alDividir, splitpay.ErrAccountNotFound},
		"acuerdo con el contacto":   {alAcordar, escrow.ErrVendedorSinCuenta},
	} {
		if !errors.Is(c.err, c.quiere) {
			t.Errorf("%s: error = %v, se esperaba %v", nombre, c.err, c.quiere)
		}
		if errors.Is(c.err, ledger.ErrCircuitoDeRevision) {
			t.Errorf("%s: a una persona se le dijo que esa es la cuenta de revision", nombre)
		}
	}
	if ahora := m.saldo(t, m.persona, "CRC"); ahora != antes {
		t.Errorf("la persona paso de %d a %d", antes, ahora)
	}
	m.exigirTotal(t, "despues de los intentos")

	// Y la consulta del nombre, que contesta lo mismo que el envio.
	for quien, c := range map[string]struct {
		pregunta, telefono string
		seVe               bool
	}{
		"una persona por el contacto":        {m.persona, telefonoDeContacto, false},
		"quien revisa por una persona":       {CuentaID, telefonoDePersona, false},
		"quien revisa por su contacto":       {CuentaID, telefonoDeContacto, true},
		"una persona por otra, como siempre": {m.persona, telefonoDePersona, true},
	} {
		d, err := m.sinpe.ConsultarDestinatario(context.Background(), c.pregunta, c.telefono)
		if err != nil || d.Registered != c.seVe {
			t.Errorf("%s: %+v, error = %v", quien, d, err)
		}
	}
}

// El cashback de un canje es dinero de la empresa: no entra al circuito, y el
// rechazo no se lleva los puntos. Con el mismo premio y el mismo fondo una
// persona si canjea: lo que frena es el candado y no otra cosa.
func TestCanjearPuntos_SeRechazaYNoSeDescuentan(t *testing.T) {
	m, _ := encendido(t)
	ctx := context.Background()
	const fondo, premioMinor, costo, tenia = int64(200_000), int64(50_000), int64(500), int64(1_000)

	puntos := loyalty.NewService(loyalty.NewRepository(m.pool), &loyalty.Options{Ledger: m.libro})
	puntos.UsarHistorial(m.tx)
	if _, err := puntos.FondearPromociones(ctx, m.otra, fondo, "TRF-PRUEBA", "fondo-revision"); err != nil {
		t.Fatal(err)
	}
	var premio string
	if err := m.pool.QueryRow(ctx, `
		INSERT INTO loyalty_rewards (name, category, points_cost, stock, active, cashback_minor)
		VALUES ('Cashback 500', 'discount', $1, -1, TRUE, $2) RETURNING id::text`, costo, premioMinor).Scan(&premio); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{CuentaID, m.persona} {
		if _, err := m.pool.Exec(ctx, `
			INSERT INTO loyalty_accounts (user_id, total_points, available_points, lifetime_points)
			VALUES ($1::uuid, $2, $2, $2)
			ON CONFLICT (user_id) DO UPDATE SET available_points = EXCLUDED.available_points`, id, tenia); err != nil {
			t.Fatal(err)
		}
	}
	disponibles := func(id string) int64 {
		return m.uno(t, `SELECT available_points::bigint FROM loyalty_accounts WHERE user_id = $1::uuid`, id)
	}
	canjear := func(id string) error {
		_, err := puntos.RedeemReward(ctx, id, &loyalty.RedeemRewardRequest{RewardID: premio})
		return err
	}

	if err := canjear(CuentaID); !errors.Is(err, ledger.ErrCircuitoDeRevision) {
		t.Errorf("error = %v, se esperaba ErrCircuitoDeRevision", err)
	}
	if n := disponibles(CuentaID); n != tenia {
		t.Errorf("le quedaron %d puntos de %d por un canje rechazado", n, tenia)
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM loyalty_redemptions WHERE user_id = $1::uuid`, CuentaID); n != 0 {
		t.Errorf("quedaron %d canjes anotados", n)
	}
	if n, err := puntos.SaldoPromociones(ctx); err != nil || n != fondo {
		t.Errorf("el fondo de promociones quedo en %d (%v), se esperaba %d", n, err, fondo)
	}
	m.exigirTotal(t, "despues del canje rechazado")

	if err := canjear(m.persona); err != nil {
		t.Fatalf("una persona, con el mismo premio y el mismo fondo: %v", err)
	}
	if n := disponibles(m.persona); n != tenia-costo {
		t.Errorf("a la persona le quedaron %d puntos, se esperaban %d", n, tenia-costo)
	}
}

// El dinero de prueba no le cuesta efectivo a la empresa ni aparece en la prueba
// de reservas que se publica: ni como reserva ni como algo que se le deba a
// alguien. Tampoco despues de gastarlo dentro del circuito.
func TestElDineroDePruebaNoTocaLasReservas(t *testing.T) {
	m := montar(t)
	ctx := context.Background()
	foto := func() map[string]testutil.SaldoDeReserva {
		t.Helper()
		r, err := testutil.ReservaYPasivo(ctx, m.pool)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	antes := foto()
	capital := map[string]int64{"CRC": m.deLaCuenta(t, "SYSTEM:CAPITAL:CRC"), "USD": m.deLaCuenta(t, "SYSTEM:CAPITAL:USD")}

	if err := m.servicio(usuarioDePrueba, contrasenaDePrueba).Aplicar(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.enviar(CuentaID, telefonoDeContacto, 1_000_000); err != nil {
		t.Fatal(err)
	}
	if err := m.pagarQR(CuentaID, QRDelComercioUSD, 2_500); err != nil {
		t.Fatal(err)
	}
	ahora := foto()
	for _, moneda := range []string{"CRC", "USD"} {
		if ahora[moneda] != antes[moneda] {
			t.Errorf("%s: reserva y pasivo pasaron de %+v a %+v", moneda, antes[moneda], ahora[moneda])
		}
		if c := m.deLaCuenta(t, "SYSTEM:CAPITAL:"+moneda); c != capital[moneda] {
			t.Errorf("%s: el capital propio paso de %d a %d", moneda, capital[moneda], c)
		}
	}
	// Y lo que se publica, que es otra consulta.
	rec := httptest.NewRecorder()
	transparency.NewHandler(m.pool).ProofOfReserves(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var publicada struct {
		Data struct {
			Currencies []struct {
				Currency string `json:"currency"`
				Pasivo   int64  `json:"user_liabilities_minor"`
			} `json:"currencies"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &publicada); err != nil || len(publicada.Data.Currencies) == 0 {
		t.Fatalf("la prueba de reservas contesto %d %s (%v)", rec.Code, rec.Body, err)
	}
	for _, c := range publicada.Data.Currencies {
		if c.Pasivo != antes[c.Currency].Pasivo {
			t.Errorf("%s: se publica que se deben %d, se esperaba %d", c.Currency, c.Pasivo, antes[c.Currency].Pasivo)
		}
	}
}

// ── Reponer ────────────────────────────────────────────────────────────────

func TestReponer_DejaTodoComoAlPrincipio(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()

	// Una revision que lo deja todo revuelto.
	if err := m.enviar(CuentaID, telefonoDeContacto, 3_000_000); err != nil {
		t.Fatal(err)
	}
	if err := m.pagarQR(CuentaID, QRDelComercioCRC, 1_000_000); err != nil {
		t.Fatal(err)
	}
	if err := m.pagarQR(CuentaID, QRDelComercioUSD, 10_000); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 3 {
		a, err := m.acordar(CuentaID, ContactoID, "CRC", 100_000)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
		if i > 0 {
			if _, err := m.acuerdos.Fund(ctx, CuentaID, a.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := m.acuerdos.Dispute(ctx, CuentaID, ids[2], "item not as described"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		g, err := m.ahorros.Create(ctx, CuentaID, &savings.CreateGoalRequest{Name: "Trip", TargetMinor: 500_000, Currency: "CRC"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := m.ahorros.Deposit(ctx, CuentaID, g.ID, 50_000, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.pool.Exec(ctx, `INSERT INTO user_totp (user_id, secret_enc, enabled) VALUES ($1, '\x01', true)`, CuentaID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pool.Exec(ctx, `UPDATE users SET language = 'ja' WHERE id = $1`, CuentaID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pool.Exec(ctx, `DELETE FROM sinpe_contacts WHERE user_id = $1`, CuentaID); err != nil {
		t.Fatal(err)
	}

	for vuelta := range 2 {
		if ok, err := s.Reponer(ctx); !ok || err != nil {
			t.Fatalf("vuelta %d: Reponer = %v, %v", vuelta, ok, err)
		}
		if n := m.saldo(t, CuentaID, "CRC"); n != objetivoCRC {
			t.Errorf("vuelta %d: %d colones, se esperaban %d", vuelta, n, objetivoCRC)
		}
		if n := m.saldo(t, CuentaID, "USD"); n != objetivoUSD {
			t.Errorf("vuelta %d: %d centavos, se esperaban %d", vuelta, n, objetivoUSD)
		}
		m.exigirTotal(t, "repuesta")
	}
	for que, sql := range map[string]string{
		"metas de ahorro":           `SELECT COUNT(*) FROM savings_goals WHERE user_id = $1`,
		"acuerdos abiertos":         `SELECT COUNT(*) FROM escrow_agreements WHERE buyer_id = $1 AND status IN ('pending', 'funded', 'disputed')`,
		"autenticadores encendidos": `SELECT COUNT(*) FROM user_totp WHERE user_id = $1 AND enabled`,
		"idiomas ajenos":            `SELECT COUNT(*) FROM users WHERE id = $1 AND language <> 'en'`,
	} {
		if n := m.uno(t, sql, CuentaID); n != 0 {
			t.Errorf("quedaron %d %s", n, que)
		}
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM sinpe_contacts WHERE user_id = $1 AND phone = $2`, CuentaID, telefonoDeContacto); n != 1 {
		t.Errorf("el contacto de prueba esta %d veces", n)
	}
	// Una devolucion por moneda, no una por vuelta.
	if n := m.uno(t, `SELECT COUNT(*) FROM transactions WHERE user_id = $1 AND type = 'refund'`, CuentaID); n != 2 {
		t.Errorf("el historial muestra %d devoluciones, se esperaban 2", n)
	}
}

func TestReponer_NoTocaNadaConAlguienAdentro(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	s.inactividad = inactividad
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
		t.Fatal(err)
	}
	if err := m.enviar(CuentaID, telefonoDeContacto, 1_000_000); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Reponer(ctx); ok || err != nil {
		t.Fatalf("Reponer = %v, %v con una sesion de hace un momento", ok, err)
	}
	if n := m.saldo(t, CuentaID, "CRC"); n != objetivoCRC-1_000_000 {
		t.Errorf("le cambio el saldo a quien esta revisando: %d", n)
	}
	// Una hora despues ya no hay nadie.
	if _, err := m.pool.Exec(ctx, `UPDATE refresh_tokens SET issued_at = issued_at - INTERVAL '61 minutes' WHERE user_id = $1`, CuentaID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Reponer(ctx); !ok || err != nil {
		t.Fatalf("Reponer una hora despues = %v, %v", ok, err)
	}
	if n := m.saldo(t, CuentaID, "CRC"); n != objetivoCRC {
		t.Errorf("quedo con %d colones", n)
	}
}

// Las tiendas prueban la eliminacion de la cuenta. Quien revisa vacia la cuenta,
// la pide, y la cuenta sigue sirviendo para la proxima revision: ni se cierra al
// dia 30 ni hay que hacer nada a mano.
func TestEliminarLaCuenta_SePuedeProbarYSeRestaura(t *testing.T) {
	m, s := encendido(t)
	ctx := context.Background()
	if err := m.enviar(CuentaID, telefonoDeContacto, objetivoCRC); err != nil {
		t.Fatalf("vaciar los colones: %v", err)
	}
	if err := m.pagarQR(CuentaID, QRDelComercioUSD, objetivoUSD); err != nil {
		t.Fatalf("vaciar los dolares: %v", err)
	}
	const correo = "reviewer@example.com"
	if _, err := m.elimina.EliminarMiCuenta(ctx, CuentaID, accountdeletion.Confirmacion{
		Password: contrasenaDePrueba, AceptaPlazo: true, CorreoParaRespuesta: correo, ConfirmacionCorreo: correo,
	}); err != nil {
		t.Fatalf("pedir la eliminacion: %v", err)
	}
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err == nil {
		t.Fatal("entro como si no hubiera pedido la eliminacion")
	}

	if n, err := m.elimina.CerrarVencidas(ctx, time.Now().AddDate(0, 0, 40), 100); n != 0 || err != nil {
		t.Fatalf("CerrarVencidas = %d, %v: cerro la cuenta de revision", n, err)
	}
	if ok, err := s.Reponer(ctx); !ok || err != nil {
		t.Fatalf("Reponer = %v, %v", ok, err)
	}
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
		t.Fatalf("la siguiente revision no puede entrar: %v", err)
	}
	if n := m.saldo(t, CuentaID, "CRC"); n != objetivoCRC {
		t.Errorf("la siguiente revision encuentra %d colones", n)
	}
	m.exigirTotal(t, "restaurada")
}

// ── La identidad y la marca ────────────────────────────────────────────────

func TestNoCambiaSuContrasenaNiSuPerfil(t *testing.T) {
	m, _ := encendido(t)
	ctx := context.Background()
	err := m.auth.ChangePassword(ctx, CuentaID, &auth.ChangePasswordRequest{
		OldPassword: contrasenaDePrueba, NewPassword: "Una-Nueva-3",
	}, auth.LoginContext{})
	if !errors.Is(err, user.ErrCuentaDeRevision) {
		t.Errorf("ChangePassword = %v, se esperaba ErrCuentaDeRevision", err)
	}
	otro := "Otro"
	if _, err := m.users.UpdateProfile(ctx, CuentaID, &user.UpdateProfileRequest{FirstName: &otro}); !errors.Is(err, user.ErrCuentaDeRevision) {
		t.Errorf("UpdateProfile = %v, se esperaba ErrCuentaDeRevision", err)
	}
	// Recuperar la contrasena se contesta como si la cuenta no existiera.
	if codigo, err := m.auth.ForgotPassword(ctx, usuarioDePrueba, auth.LoginContext{}); codigo != "" || err != nil {
		t.Errorf("ForgotPassword devolvio un codigo=%v, %v", codigo != "", err)
	}
	if n := m.uno(t, `SELECT COUNT(*) FROM password_reset_tokens WHERE user_id = $1`, CuentaID); n != 0 {
		t.Errorf("quedaron %d codigos de recuperacion", n)
	}
	if err := m.entrar(usuarioDePrueba, contrasenaDePrueba); err != nil {
		t.Errorf("la contrasena dejo de servir: %v", err)
	}
}

// La marca se fija al crear la fila. Ponersela a una persona le congelaria su
// dinero; quitarsela a la cuenta de prueba soltaria el dinero de prueba.
func TestLaMarcaNoSePoneNiSeQuita(t *testing.T) {
	m, _ := encendido(t)
	for nombre, c := range map[string]struct {
		sql string
		id  string
	}{
		"ponersela a una persona":  {`UPDATE users SET cuenta_revision = true WHERE id = $1`, m.persona},
		"quitarsela a la cuenta":   {`UPDATE users SET cuenta_revision = false WHERE id = $1`, CuentaID},
		"hacerla administradora":   {`UPDATE users SET role = 'admin' WHERE id = $1`, CuentaID},
		"que entre sin contrasena": {`UPDATE users SET demo_login = true WHERE id = $1`, CuentaID},
	} {
		if _, err := m.pool.Exec(context.Background(), c.sql, c.id); err == nil {
			t.Errorf("%s: la base lo acepto", nombre)
		}
	}
}
