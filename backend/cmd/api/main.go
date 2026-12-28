package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/kiramopay/backend/internal/accountdeletion"
	"github.com/kiramopay/backend/internal/adminusers"
	"github.com/kiramopay/backend/internal/appversion"
	"github.com/kiramopay/backend/internal/assistant"
	"github.com/kiramopay/backend/internal/audit"
	"github.com/kiramopay/backend/internal/auth"
	"github.com/kiramopay/backend/internal/b2b"
	"github.com/kiramopay/backend/internal/budget"
	"github.com/kiramopay/backend/internal/buildinfo"
	"github.com/kiramopay/backend/internal/capital"
	"github.com/kiramopay/backend/internal/cards"
	"github.com/kiramopay/backend/internal/config"
	"github.com/kiramopay/backend/internal/country"
	"github.com/kiramopay/backend/internal/crypto"
	"github.com/kiramopay/backend/internal/database"
	"github.com/kiramopay/backend/internal/docs"
	"github.com/kiramopay/backend/internal/escrow"
	"github.com/kiramopay/backend/internal/fraud"
	"github.com/kiramopay/backend/internal/kyc"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/loyalty"
	"github.com/kiramopay/backend/internal/marketplace"
	"github.com/kiramopay/backend/internal/messaging"
	"github.com/kiramopay/backend/internal/mfa"
	"github.com/kiramopay/backend/internal/middleware"
	"github.com/kiramopay/backend/internal/notification"
	"github.com/kiramopay/backend/internal/observability"
	"github.com/kiramopay/backend/internal/particiones"
	"github.com/kiramopay/backend/internal/payment"
	"github.com/kiramopay/backend/internal/payout"
	"github.com/kiramopay/backend/internal/plans"
	"github.com/kiramopay/backend/internal/qrpayment"
	"github.com/kiramopay/backend/internal/reconcile"
	"github.com/kiramopay/backend/internal/recurring"
	"github.com/kiramopay/backend/internal/revision"
	"github.com/kiramopay/backend/internal/salud"
	"github.com/kiramopay/backend/internal/savings"
	"github.com/kiramopay/backend/internal/sinpe"
	"github.com/kiramopay/backend/internal/splitpay"
	"github.com/kiramopay/backend/internal/transaction"
	"github.com/kiramopay/backend/internal/transparency"
	"github.com/kiramopay/backend/internal/uif"
	"github.com/kiramopay/backend/internal/user"
	"github.com/kiramopay/backend/internal/wallet"
	ws "github.com/kiramopay/backend/internal/websocket"
	jwtpkg "github.com/kiramopay/backend/pkg/jwt"
)

// metricsAuth optionally protects /metrics with a bearer token. When token is
// empty the endpoint stays open; when set, callers must present it as either an
// "Authorization: Bearer <token>" header or a ?token= query parameter.
func metricsAuth(token string, next http.HandlerFunc) http.HandlerFunc {
	if token == "" {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token && r.URL.Query().Get("token") != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func main() {
	cfg := config.Load()
	if err := cfg.ValidateForProduction(); err != nil {
		log.Fatalf("Config validation failed: %v", err)
	}
	// The client-IP trust boundary is a deployment fact, so it is chosen by env
	// var; an invalid value must stop the boot, not degrade silently.
	if err := middleware.ConfigureClientIP(os.Getenv("CLIENT_IP_SOURCE")); err != nil {
		log.Fatalf("Config validation failed: %v", err)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	// ── Telemetry (OpenTelemetry traces + metrics) ───────────────────────
	// No-op unless OTEL_EXPORTER_OTLP_ENDPOINT is set.
	tracingShutdown, err := observability.Init(context.Background(), observability.Config{
		Enabled:     cfg.Telemetry.Endpoint != "",
		Endpoint:    cfg.Telemetry.Endpoint,
		Insecure:    cfg.Telemetry.Insecure,
		ServiceName: "kiramopay-api",
		Environment: cfg.Server.Environment,
		SampleRatio: cfg.Telemetry.SampleRatio,
	}, logger)
	if err != nil {
		log.Fatalf("Failed to init tracing: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tracingShutdown(ctx)
	}()

	pool, err := database.NewPostgresPool(cfg.Database)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer pool.Close()
	log.Println("Connected to PostgreSQL")

	// PII at rest (cedula/phone/email) is encrypted with a key read from the
	// kiramopay.encryption_key GUC (migration 024). Outside development, fail fast
	// at boot if it's missing/short instead of erroring on the first PII access.
	if cfg.Server.Environment != "development" {
		if err := database.VerifyEncryptionKey(context.Background(), pool); err != nil {
			log.Fatalf("PII encryption not configured: %v", err)
		}
		log.Println("PII encryption key present")
	}

	if os.Getenv("RUN_MIGRATIONS") == "true" {
		migDir := os.Getenv("MIGRATIONS_DIR")
		if migDir == "" {
			migDir = "./migrations"
		}
		log.Printf("Running migrations from %s ...", migDir)
		if err := database.RunMigrations(context.Background(), pool, migDir); err != nil {
			log.Fatalf("Migrations failed: %v", err)
		}
		log.Println("Migrations up to date")
	}

	// Un CREATE INDEX CONCURRENTLY interrumpido deja el indice existente pero
	// invalido, y el IF NOT EXISTS del reintento lo da por bueno: la migracion
	// pasa a verde y la consulta que dependia de el recorre la tabla entera sin
	// que nada lo diga. Esto lo grita.
	if malos, err := database.InvalidIndexes(context.Background(), pool); err != nil {
		log.Printf("Warning: could not check for invalid indexes: %v", err)
	} else if len(malos) > 0 {
		log.Printf("WARNING: invalid index(es) present, queries relying on them are doing full scans: %v "+
			"(fix with DROP INDEX CONCURRENTLY <name> and redeploy)", malos)
	}

	redisClient, err := database.NewRedisClient(cfg.Redis)
	if err != nil {
		log.Fatalf("Failed to connect to Redis: %v", err)
	}
	defer redisClient.Close()
	log.Println("Connected to Redis")

	// Seed demo users (idempotent — skips if cedula already exists).
	// Runs automatically in `development`, and on demand in any other
	// environment if SEED_DEMO=true. Used to populate Keilor + Admin on
	// the free-tier deploy.
	if cfg.Server.Environment == "development" || os.Getenv("SEED_DEMO") == "true" {
		if err := database.SeedDevelopment(context.Background(), pool, cfg.Server.Environment == "development"); err != nil {
			log.Printf("Warning: seed failed: %v", err)
		}
	}

	jwtManager := jwtpkg.NewManager(cfg.JWT.Secret, cfg.JWT.AccessDuration, cfg.JWT.RefreshDuration)

	// ── Audit ────────────────────────────────────────────────────────────
	auditRepo := audit.NewRepository(pool)
	auditLogger := audit.NewLogger(auditRepo, 1000)
	defer auditLogger.Stop()
	auditHandler := audit.NewHandler(auditRepo, auditLogger)

	// ── Lockout store ────────────────────────────────────────────────────
	// Los 15 minutos los citan los avisos de bloqueo de la app (las claves que
	// terminan en _locked, en src/i18n/languages): si cambian, cambiar
	// tambien esos textos.
	lockoutStore := middleware.NewRedisLockoutStore(redisClient, 15*time.Minute)

	// ── Ledger engine ────────────────────────────────────────────────────
	ledgerEngine := ledger.NewEngine(pool, logger)

	// ── Repositories ─────────────────────────────────────────────────────
	userRepo := user.NewRepository(pool)
	walletRepo := wallet.NewRepository(pool)
	authRepo := auth.NewRepository(pool, redisClient)
	// Pone al dia las marcas auth:blocked:<id> contra la BD: repone las que
	// faltan (FLUSHDB, reinicio, eviccion) y borra las que sobran (un desbloqueo
	// que se corto entre el DEL y el UPDATE). Sin marca una cuenta bloqueada
	// sigue fuera por BD (sesiones revocadas), solo que responde SESSION_REVOKED
	// en vez de ACCOUNT_BLOCKED: por eso una falla aqui advierte, no detiene el
	// boot. El barrido repite este mismo repaso cada tanto.
	if puestas, quitadas, err := authRepo.ReconcileBlockedMarks(context.Background()); err != nil {
		log.Printf("Warning: could not reconcile blocked-user marks in Redis: %v", err)
	} else if puestas > 0 || quitadas > 0 {
		log.Printf("Reconciled blocked-user marks in Redis: %d restored, %d cleared", puestas, quitadas)
	}
	txRepo := transaction.NewRepository(pool)
	sinpeRepo := sinpe.NewRepository(pool)
	paymentRepo := payment.NewRepository(pool)
	cryptoRepo := crypto.NewRepository(pool)
	priceService := crypto.NewPriceService()
	// CoinGecko limita las IPs compartidas de Render (429 desde el primer
	// intento), asi que sin clave el modulo cripto queda sin precios. La clave
	// Demo gratuita usa el host publico con su propia cabecera; la Pro, si
	// algun dia se paga, manda sobre la Demo.
	if k := os.Getenv("COINGECKO_API_KEY"); k != "" {
		priceService.SetDemoAPIKey(k)
	}
	if k := os.Getenv("COINGECKO_PRO_API_KEY"); k != "" {
		priceService.SetAPIKey(k)
	}
	// La variable puede estar cruzada (una Demo en la variable Pro recibe 401 en
	// cada llamada y nadie ve precios): se comprueba la clave contra /ping y,
	// si el otro plan la acepta, el servicio cambia solo. El resultado sale en
	// el log y en /health ("crypto_prices"), para no tener que adivinar.
	// En una goroutine: son dos llamadas de red a un tercero y no pueden
	// demorar la apertura del puerto. Cripto sin precios unos segundos mas es
	// preferible a un arranque que el health check del proveedor pueda tomar
	// por caido. El servicio ya es seguro para uso concurrente.
	go func() {
		probeCtx, cancelProbe := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancelProbe()
		plan, st, err := priceService.AutoDetectPlan(probeCtx)
		switch {
		case err != nil:
			log.Printf("Warning: no se pudo comprobar la clave de CoinGecko (%v); se usa la configuracion tal cual", err)
		case plan == crypto.PlanNone:
			log.Println("CoinGecko sin clave: el tier compartido limita por IP, cripto quedara sin precios")
		default:
			log.Printf("CoinGecko plan=%s status=%d", plan, st)
		}
	}()
	// Las particiones de `transactions` se agotan solas: la tabla no tiene
	// particion DEFAULT, asi que cuando se acaban, TODO movimiento de dinero
	// falla al insertar su fila. Las funciones de base existen desde las
	// migraciones 014 y 023 —la segunda dice "Call this from CronJob"— y ese
	// CronJob nunca existio. Este es.
	particionesSvc := particiones.NewServicio(pool, slog.Default())
	particionesSvc.Iniciar(context.Background())

	kycRepo := kyc.NewRepository(pool)
	uifRepo := uif.NewRepository(pool)

	// La cola de cumplimiento puede ser estructuralmente incapaz de recibir un
	// caso: los umbrales de reporte siguen la Ley 8204 (~USD 10.000) y los topes
	// de KYC de esta aplicacion son mucho mas bajos, asi que el agregado del dia
	// no llega nunca. No es necesariamente un error —es la consecuencia de tener
	// topes bajos— pero un control que no puede dispararse y no lo dice se lee
	// como un control que funciona y no encuentra nada.
	{
		// Las transacciones multiples del mes calendario (migracion 080; antes
		// los 30 dias de la 065) SI son alcanzables con el tope mensual del
		// nivel mas alto, y las entradas no tienen tope. El aviso solo se da si
		// ninguna de las reglas puede dispararse: antes gritaba siempre, y un
		// aviso que no cambia deja de leerse.
		//
		// El umbral es uno, en dolares, y los agregados juntan las monedas: los
		// topes de cada moneda se suman por su equivalente con el tipo de cambio
		// oficial guardado. Sin el, el colon no se suma y el aviso lo dice.
		maxKYC := kyc.LevelLimits[kyc.LevelComplete]
		porDolar := map[string]float64{}
		if tasa, _, err := country.NewRepository(pool).TipoDeCambioConEdad(context.Background(), "USD", "CRC"); err == nil {
			porDolar["CRC"] = tasa
		}
		mensual := uif.DiagnosticoAcumulado(uif.DefaultThresholds(), map[string]int64{
			"CRC": maxKYC.MonthlyMinor,
			"USD": maxKYC.MonthlyMinorUSD,
		}, porDolar)
		diario := uif.Diagnostico(uif.DefaultThresholds(), map[string]int64{
			"CRC": maxKYC.DailyMinor,
			"USD": maxKYC.DailyMinorUSD,
		}, porDolar)
		if !diario.Alcanzable && !mensual.Alcanzable {
			log.Printf("AVISO UIF: diario %s; mes %s: la cola de cumplimiento no puede recibir un caso. "+
				"Revisar con el area de cumplimiento.", diario, mensual)
		}
	}

	marketplaceRepo := marketplace.NewRepository(pool)
	loyaltyRepo := loyalty.NewRepository(pool)
	qrRepo := qrpayment.NewRepository(pool)
	splitRepo := splitpay.NewRepository(pool)
	cardsRepo := cards.NewRepository(pool)
	fraudRepo := fraud.NewRepository(pool)
	countryRepo := country.NewRepository(pool)
	budgetRepo := budget.NewRepository(pool)
	recurringRepo := recurring.NewRepository(pool)
	savingsRepo := savings.NewRepository(pool)

	// ── Messaging (SMS / email delivery) ─────────────────────────────────
	// Real OTP and password-reset delivery. Each sender is nil until its provider
	// is configured (SMS_PROVIDER/TELNYX_* for SMS, EMAIL_PROVIDER/SMTP_* for
	// email), in which case the flow falls back to the dev-only secret echo —
	// same no-op gating as the assistant and web push.
	msgCfg := messaging.LoadConfig()
	smsSender := messaging.NewSMSSender(msgCfg.SMS)
	emailSender := messaging.NewEmailSender(msgCfg.Email)
	// A wrong EMAIL_PROVIDER value leaves emailSender nil and the service boots as
	// if nothing happened, while password-reset mail silently stops being sent.
	// Warn loudly instead: this is the failure mode of editing the variables by
	// hand in the deployment dashboard.
	if reason := messaging.EmailMisconfigured(msgCfg.Email); reason != "" {
		log.Printf("WARNING: email delivery is disabled — %s", reason)
	}
	// Fail closed on a lockout misconfiguration: requiring phone verification with
	// no SMS provider means nobody could ever obtain a registration code.
	if cfg.Server.RequirePhoneVerification && smsSender == nil {
		log.Fatal("REQUIRE_PHONE_VERIFICATION is on but no SMS provider is configured (set SMS_PROVIDER=telnyx + TELNYX_API_KEY + TELNYX_FROM)")
	}

	// ── MFA service ──────────────────────────────────────────────────────
	mfaSvc := mfa.NewService(pool, &mfa.Config{
		ThresholdCRCMinor: mfa.UmbralCRC,
		ThresholdUSDMinor: mfa.UmbralUSD,
		VerifyWindow:      5 * time.Minute,
		// Authenticator secrets are encrypted at rest with a key derived from
		// JWT_SECRET. The domain prefix keeps this AES key distinct from the
		// webhook-secret key and from the JWT signing secret (key separation),
		// so analysis of one ciphertext domain never reveals another's key.
		TOTPEncryptionKey: []byte("kiramopay-totp-secret\x00" + cfg.JWT.Secret),
		// Encender y apagar el segundo factor cambia que tan protegida esta la
		// cuenta: va al mismo rastro que un cambio de contrasena.
		AuditLogger: auditLogger,
		// Deliver the step-up code by SMS when a provider is configured; the phone
		// is resolved from the encrypted user record on demand.
		SMS: smsSender,
		PhoneLookup: func(ctx context.Context, userID string) (string, error) {
			u, err := userRepo.FindByID(ctx, userID)
			if err != nil {
				return "", err
			}
			return u.Phone, nil
		},
	})

	// ── Services ─────────────────────────────────────────────────────────
	kycService := kyc.NewService(kycRepo, &kyc.Options{
		AuditLogger: auditLogger,
		// Automated N1 identity check against the free Hacienda registry
		// (public endpoints by default; fail-open when unreachable).
		Hacienda: kyc.NewHaciendaClient("", ""),
	})
	// La UIF compara cada movimiento por su equivalente en dolares (la ley fija
	// US$10.000 o su equivalente) con la venta de referencia del BCCR del dia en
	// que ocurrio, que guarda el actualizador del tipo de cambio. Una venta vieja
	// se usa igual y da la alarma; sin ninguna, abre un caso manual. El mes
	// anterior se cierra solo, con la venta del ultimo dia del mes.
	uifService := uif.NewService(uifRepo, &uif.Options{AuditLogger: auditLogger})
	uifService.IniciarCierres(context.Background(), time.Hour)
	adminUsersService := adminusers.NewService(userRepo, authRepo, &adminusers.Options{AuditLogger: auditLogger})
	// Loyalty nace ANTES que auth: el registro con codigo de invitacion le
	// acredita el bono al referidor a traves de Referrals. Si se construyera
	// despues, Referrals quedaria nil y nadie cobraria sin que nada fallara.
	loyaltyService := loyalty.NewService(loyaltyRepo, &loyalty.Options{
		ReferralBonusPoints: cfg.Loyalty.ReferralBonusPoints,
		// El cashback se paga desde la cuenta de promociones (migracion 066).
		Ledger:      ledgerEngine,
		AuditLogger: auditLogger,
	})
	// Aviso ruidoso: la entrada sin contrasena es una puerta abierta mientras
	// este encendida. Que quede en el log de arranque es lo unico que separa
	// "la encendi para una demostracion" de "quedo encendida y nadie se dio
	// cuenta".
	if cfg.Server.DemoLoginEnabled {
		log.Println("ATENCION: DEMO_LOGIN_ENABLED esta encendida. Las cuentas marcadas con " +
			"demo_login entran SIN CONTRASENA desde cualquier parte de internet. " +
			"Apagarla al terminar la demostracion.")
	}
	authService := auth.NewService(authRepo, userRepo, walletRepo, jwtManager, &auth.Options{
		LockoutStore:             lockoutStore,
		AuditLogger:              auditLogger,
		Screener:                 kycService,
		Referrals:                loyaltyService,
		MaxLoginAttempts:         5,
		IdleTimeout:              cfg.JWT.IdleTimeout,
		AbsoluteTimeout:          cfg.JWT.RefreshDuration,
		RequirePhoneVerification: cfg.Server.RequirePhoneVerification,
		DemoLoginEnabled:         cfg.Server.DemoLoginEnabled,
		SMSSender:                smsSender,
		EmailSender:              emailSender,
		PublicAppURL:             msgCfg.PublicAppURL,
	})
	// El perfil dice que cuentas entran sin contrasena con la misma bandera del
	// login, para que la app no les ofrezca cambiar una contrasena que no tienen.
	userService := user.NewService(userRepo).ConEntradaDeDemostracion(cfg.Server.DemoLoginEnabled)
	walletService := wallet.NewService(walletRepo)
	// El motor de riesgo se construye ANTES que el servicio de transacciones
	// porque este ultimo lo consulta en el camino de salida. Hasta ahora solo
	// era alcanzable por POST /fraud/assess y no frenaba nada: la restriccion
	// que ponia el administrador dejaba a la cuenta moviendo plata igual.
	fraudService := fraud.NewService(fraudRepo)
	txService := transaction.NewService(txRepo, walletRepo, ledgerEngine, &transaction.Options{
		AuditLogger: auditLogger,
		MFA:         mfaSvc,
		UIF:         uifService,
		Risk:        fraudService,
		Logger:      logger,
	})
	// El cashback de puntos anota su movimiento en el historial, y el servicio de
	// puntos se construye antes que este (la autenticacion lo necesita para los
	// referidos): se conecta aca.
	loyaltyService.UsarHistorial(txService)
	// Notification service is created early so domains (e.g. SINPE) can notify
	// users on real events. Web push is gated on VAPID config; history is always
	// persisted.
	notifRepo := notification.NewRepository(pool)
	notifService := notification.NewService(notifRepo, cfg.VAPID.PublicKey, cfg.VAPID.PrivateKey)
	// Avisos de la app instalada. Una cuenta de servicio ilegible no tumba el
	// arranque: los avisos nativos quedan apagados y el log lo dice.
	if enviadorFCM, err := notification.NuevoEnviadorFCM(cfg.FCM.CuentaDeServicio); err != nil {
		slog.Error("FCM_SERVICE_ACCOUNT_JSON invalida: avisos nativos apagados", "error", err)
	} else if enviadorFCM != nil {
		notifService.SetEnviadorFCM(enviadorFCM)
		slog.Info("avisos nativos (FCM) habilitados")
	}
	sinpeService := sinpe.NewService(sinpeRepo, txService, walletRepo, userRepo, &sinpe.Options{
		AuditLogger: auditLogger,
		Notifier:    notifService,
	})
	// Webhook signing secrets are encrypted at rest with a key derived from
	// JWT_SECRET. The domain prefix keeps this AES key distinct from the
	// TOTP-secret key (key separation).
	b2bCipher := b2b.NewCipher([]byte("kiramopay-webhook-secret\x00" + cfg.JWT.Secret))
	b2bRepo := b2b.NewRepository(pool)
	b2bService := b2b.NewService(b2bRepo, b2bCipher, auditLogger, logger)
	escrowRepo := escrow.NewRepository(pool)
	escrowService := escrow.NewService(escrowRepo, ledgerEngine, &escrow.Options{
		Cuentas:     userRepo, // resuelve al vendedor por telefono; ver escrow/contraparte.go
		MFA:         mfaSvc,
		UIF:         uifService,
		Events:      b2bService, // escrow lifecycle → merchant webhooks
		History:     txService,  // fund/release/refund visible in tx history
		AuditLogger: auditLogger,
		// Un acuerdo fondeado vence: el vendedor tiene un plazo para marcar
		// la entrega y, desde ahi, el comprador otro para liberar o reclamar.
		// Ver migrations/064_escrow_con_plazos.sql.
		Plazos: &escrow.Plazos{
			DiasParaEntregar: cfg.Escrow.DiasParaEntregar,
			DiasParaRevisar:  cfg.Escrow.DiasParaRevisar,
		},
		Notifier: notifService,
	})
	// Payouts — ledger-backed outbound payments over pluggable rails. Only the
	// deterministic mock rail is registered today; real rails (SINPE
	// participant, dLocal, Circle/USDC) are added by registering an adapter; the
	// ledger side needs no extra account (a payout moves reserve and liability).
	payoutRegistry := payout.NewRegistry()
	// The mock rail debits the user's real wallet but never actually disburses,
	// so it must NEVER be reachable in production. Only register it outside
	// production; with an empty registry in prod the payout routes reject every
	// request (Service.Create validates the rail is registered) until a real
	// rail (SINPE participant / dLocal / Circle) is wired.
	if cfg.Server.Environment != "production" {
		if err := payoutRegistry.Register(payout.NewMockRail()); err != nil {
			log.Fatalf("register mock payout rail: %v", err)
		}
	} else {
		log.Println("payout: no real rail configured for production — payout endpoints will reject requests")
	}
	payoutRepo := payout.NewRepository(pool)
	payoutService := payout.NewService(payoutRepo, ledgerEngine, payoutRegistry, &payout.Options{
		MFA:         mfaSvc,
		UIF:         uifService,
		Events:      b2bService, // payout lifecycle → merchant webhooks
		History:     txService,  // payout_sent / payout_refund visible in tx history
		AuditLogger: auditLogger,
		Logger:      logger,
	})
	// Pago de recibos y recargas: sin convenio con la empresa o el operador,
	// cobrar solo debita la billetera y saca la plata de la reserva, sin
	// entrega y sin reverso. Misma politica que el registro de rieles de
	// payouts de mas arriba: fuera de produccion se permite para las demos.
	paymentService := payment.NewService(paymentRepo, txService, &payment.Options{
		ConveniosActivos: cfg.Server.Environment != "production",
	})
	// El cobro por QR avisa al cobrador: un mostrador vive de saber "ya entro",
	// y con un rotulo pegado no hay hoja que cerrar. Es el mismo riel que ya usa
	// SINPE.
	qrService := qrpayment.NewService(qrRepo, txService, userRepo, &qrpayment.Options{
		Notifier: notifService,
		// Cambiar el plan de un comercio es una accion de administrador.
		AuditLogger: auditLogger,
		// Cerrar el comercio se confirma con la contrasena y, si la persona lo
		// tiene encendido, el codigo del autenticador; con el mismo tope que
		// cambiar la contrasena.
		TOTP:                mfaSvc,
		Lockout:             lockoutStore,
		MaxIntentosDeCierre: 5,
		// Cobrar con Lightning en la billetera propia del comercio: el servidor
		// pide la factura a la direccion del comercio y verifica el pago con el
		// preimage, sin recibir ni mover bitcoin (cobro_lightning.go).
		Lightning: opcionesLightning(cfg.Server.Environment == "production",
			priceService.GetPrice, countryRepo.TipoDeCambioParaCobrar),
	})
	// El precio de cripto lo pone el servidor, y para cotizar en colones usa el
	// MISMO tipo de cambio que sirve el resto de la aplicacion, no una constante
	// suelta. Sin tipo de cambio no se puede cotizar en colones, y entonces no
	// se opera: es preferible a operar con un numero inventado.
	//
	// Y ese tipo de cambio tiene que estar CONFIRMADO: estuvo congelado en 515
	// mientras el oficial bajaba a 450, y cada operacion en colones se cotizaba
	// con un 14 % de desvio. Un tipo de cambio que la fuente no confirmo dentro
	// de country.EdadMaximaTipoDeCambio llega como precio viejo, igual que un
	// precio de cripto vencido, y la pantalla ya sabe mostrar ese caso.
	//
	// Las Opciones son las del envio entre personas. El destinatario no se
	// escribe: se escanea, y quien sabe leer un codigo QR es qrService — por eso
	// se construye antes que cripto. Sin el, enviar responde que no esta
	// disponible en vez de adivinar a quien le llega.
	//
	// Comprar, convertir y apartar anotan cripto que no tiene nada detras (ver
	// crypto/pausa.go). Misma politica que los convenios de recibos y los cobros
	// del marketplace: fuera de produccion se permite para las demos. El mismo
	// valor va a /transparency/fees, que no anuncia como gratis lo que esta en
	// pausa.
	comprasCriptoEnPausa := cfg.Server.Environment == "production"
	cryptoService := crypto.NewService(cryptoRepo, priceService, txService,
		func(ctx context.Context, from, to string) (float64, error) {
			tasa, err := countryRepo.TipoDeCambioParaCobrar(ctx, from, to)
			if errors.Is(err, country.ErrTipoDeCambioViejo) {
				return 0, fmt.Errorf("%w: %v", crypto.ErrPrecioViejo, err)
			}
			return tasa, err
		},
		&crypto.Opciones{
			Destinatarios:  qrService,
			MFA:            mfaSvc,
			UIF:            uifService,
			Avisos:         notifService,
			Logger:         logger,
			ComprasEnPausa: comprasCriptoEnPausa,
			// La billetera propia (las llaves en el telefono) espera el criterio
			// del abogado sobre la Ley 10961. Se abre con BILLETERA_PROPIA=abierta
			// sin publicar otra version; las cuentas de demostracion la ven siempre.
			BilleteraPropiaEnEspera: cfg.Server.Environment == "production" &&
				os.Getenv("BILLETERA_PROPIA") != "abierta",
			// La boveda de herencia (dentro de la billetera propia) espera la
			// prueba en un telefono real y el criterio del abogado. Se abre con
			// HERENCIA_BITCOIN=abierta; las cuentas de demostracion la ven siempre.
			HerenciaEnEspera: cfg.Server.Environment == "production" &&
				os.Getenv("HERENCIA_BITCOIN") != "abierta",
		})

	// El tipo de cambio oficial, traido cada hora. Sin esto la tasa de arriba
	// nunca se confirma y cripto en colones no opera.
	//
	// Con BCCR_TOKEN el dolar sale del Banco Central (SDDE) y, si falla, de
	// Hacienda, que republica el mismo tipo de referencia. Sin el token sale de
	// Hacienda como antes, y /health (tipo_de_cambio.falta) dice que variable
	// falta. El euro sigue saliendo de Hacienda. La fila guardada y /health dicen
	// de donde salio cada pasada: "bccr" o "hacienda".
	fuenteDelDolar := country.NewFuenteDelDolar(os.Getenv(country.VariableTokenBCCR))
	if falta := fuenteDelDolar.Faltantes(); len(falta) > 0 {
		logger.Warn("tipo de cambio: el dolar sale de Hacienda porque falta la variable de entorno del BCCR",
			"falta", falta)
	}
	tipoDeCambio := country.NewActualizador(countryRepo, fuenteDelDolar, time.Hour, logger)
	tipoDeCambioCtx, tipoDeCambioCancel := context.WithCancel(context.Background())
	defer tipoDeCambioCancel()
	go tipoDeCambio.Run(tipoDeCambioCtx)

	// Viajes y pedidos: el precio lo inventa el servicio (rand) y el socio es
	// una lista fija, asi que cobrar debitaria la billetera real contra un monto
	// que nadie cotizo. Misma politica que los rieles de payouts. Sin cobro, en
	// produccion tampoco se piden viajes ni se conectan socios, y la pantalla
	// no ofrece el modulo (GET /marketplace/availability).
	marketplaceService := marketplace.NewService(marketplaceRepo, ledgerEngine, txService, &marketplace.Options{
		CobrosActivos: cfg.Server.Environment != "production",
	})
	splitService := splitpay.NewService(splitRepo, txService, userRepo)
	// Topes por plan personal (decision del dueno del 13-09-2026). Solo frenan
	// la creacion: quien ya tiene mas que su plan conserva lo que tiene. Los
	// mismos valores se publican en /transparency/fees.
	topesMetas := plans.Topes{Free: cfg.Planes.MetasFree, Plus: cfg.Planes.MetasPlus, Pro: cfg.Planes.MetasPro}
	topesTarjetas := plans.Topes{Free: cfg.Planes.TarjetasFree, Plus: cfg.Planes.TarjetasPlus, Pro: cfg.Planes.TarjetasPro}
	cardsService := cards.NewService(cardsRepo)
	cardsService.SetTopes(topesTarjetas)
	// Remesa a otro pais: sin corresponsal que la entregue, marcarla completada
	// le dice al remitente que su plata cruzo la frontera sin que haya salido
	// nada. Misma politica que los convenios de recibos y los cobros del
	// marketplace: fuera de produccion se permite para las demos.
	countryService := country.NewService(countryRepo, &country.Options{
		CorresponsalActivo: cfg.Server.Environment != "production",
	})
	budgetService := budget.NewService(budgetRepo)
	recurringService := recurring.NewService(recurringRepo)
	savingsService := savings.NewService(savingsRepo, ledgerEngine, txService)
	savingsService.SetTopes(topesMetas)
	// Interes en los planes de pago. Registra la intencion, no cobra: hoy no
	// hay pasarela ni suscripcion en la aplicacion.
	plansService := plans.NewService(pool, &plans.Options{AuditLogger: auditLogger})

	// Conversational assistant. The LLM stays a true nil interface when no
	// provider key is set, so the service reports itself unavailable instead of
	// wrapping a nil pointer. Claude (Anthropic) takes precedence over Gemini
	// when both keys are present.
	var (
		assistantLLM    assistant.LLM
		assistantScreen assistant.Screener
	)
	switch {
	case cfg.Anthropic.APIKey != "":
		claudeClient := assistant.NewClaudeClient(cfg.Anthropic.APIKey, cfg.Anthropic.Model, 20*time.Second)
		assistantLLM = claudeClient
		// Filtro de alcance (solo KiramoPay) antes de cada turno, con la misma
		// llave y Claude Haiku 5.5; ver internal/assistant/scope.go.
		assistantScreen = claudeClient
	case cfg.Gemini.APIKey != "":
		assistantLLM = assistant.NewGeminiClient(cfg.Gemini.APIKey, cfg.Gemini.Model, 20*time.Second)
	}
	// Server-side conversation history, per-plan limits (max threads + messages
	// per thread). Persists regardless of whether the LLM is configured.
	assistantConvService := assistant.NewConversationService(
		assistant.NewPgConversationStore(pool),
		userRepo.GetPlan,
		map[string]int{"free": cfg.Anthropic.ConvLimitFree, "plus": cfg.Anthropic.ConvLimitPlus, "pro": cfg.Anthropic.ConvLimitPro},
		map[string]int{"free": cfg.Anthropic.MsgLimitFree, "plus": cfg.Anthropic.MsgLimitPlus, "pro": cfg.Anthropic.MsgLimitPro},
	)

	// Daily usage quota (Redis-backed) so the paid model-API budget can't be
	// drained. Per-plan limits; the user's plan is resolved from the DB. Only
	// wired when the assistant is actually configured.
	assistantOpts := []assistant.ServiceOption{assistant.WithConversations(assistantConvService)}
	// cuotaAsistente queda nil sin asistente configurado: en ese caso la cuota
	// diaria no es un beneficio que se entregue y /fees no la publica.
	var cuotaAsistente *assistant.RedisQuota
	if assistantLLM != nil {
		planLimits := map[string]int{
			"free": cfg.Anthropic.UserDailyLimit,
			"plus": cfg.Anthropic.PlusDailyLimit,
			"pro":  cfg.Anthropic.ProDailyLimit,
		}
		cuotaAsistente = assistant.NewRedisQuota(redisClient, planLimits, cfg.Anthropic.GlobalDailyLimit, userRepo.GetPlan)
		assistantOpts = append(assistantOpts, assistant.WithLimiter(cuotaAsistente))
	}
	if assistantScreen != nil {
		assistantOpts = append(assistantOpts, assistant.WithScreener(assistantScreen))
	}
	assistantService := assistant.NewService(
		assistantLLM,
		// El resumen por periodo y los tipos de cambio son los mismos servicios que
		// alimentan el Inicio: el asistente cuenta con las mismas fuentes que la
		// pantalla y por eso da las mismas cifras.
		assistant.NewTools(walletService, txService, budgetService, paymentService,
			assistant.WithResumen(txService), assistant.WithTipoDeCambio(countryService)),
		auditLogger,
		logger,
		assistantOpts...,
	)

	// ── Handlers ─────────────────────────────────────────────────────────
	// devMode gates dev-only secret echoes (password-reset token, MFA code).
	// It is derived from trusted server config, NEVER from a request header.
	devMode := cfg.Server.Environment == "development"
	// Mark the session cookie Secure (and use the __Host- name) outside of local
	// development, where the API is served over HTTPS.
	authHandler := auth.NewHandler(authService, auth.CookieConfig{
		Secure: cfg.Server.Environment != "development",
	}, devMode)
	userHandler := user.NewHandler(userService)
	walletHandler := wallet.NewHandler(walletService)
	txHandler := transaction.NewHandler(txService)
	sinpeHandler := sinpe.NewHandler(sinpeService)
	paymentHandler := payment.NewHandler(paymentService)
	cryptoHandler := crypto.NewHandler(cryptoService)
	mfaHandler := mfa.NewHandler(mfaSvc, devMode)
	escrowHandler := escrow.NewHandler(escrowService)
	payoutHandler := payout.NewHandler(payoutService)
	assistantHandler := assistant.NewHandler(assistantService, assistantConvService)
	b2bHandler := b2b.NewHandler(b2bService)
	kycHandler := kyc.NewHandler(kycService)
	uifHandler := uif.NewHandler(uifService)
	adminUsersHandler := adminusers.NewHandler(adminUsersService)
	// Eliminar la cuenta: la persona la pide desde la app (reautenticada) o
	// desde la pagina web (con codigo). El dia 0 queda bloqueada y el libro
	// cerrado; durante 30 dias puede reactivarla al entrar; el dia 30 el barrido
	// la cierra, y al vencer la conservacion legal la desasocia. La fila de
	// users nunca se borra; el diario del dinero no se toca.
	accountDeletionService := accountdeletion.NewService(pool, userRepo, &accountdeletion.Options{
		TOTP:        mfaSvc,
		Lockout:     lockoutStore,
		MaxIntentos: 5,
		Email:       emailSender,
		SMS:         smsSender,
		Marcas:      authRepo,
		Logger:      logger,
	})
	accountDeletionHandler := accountdeletion.NewHandler(accountDeletionService, authHandler.EndSession)
	// El login ofrece la reactivacion durante el plazo.
	authService.SetCuentasPorEliminar(accountDeletionService)
	transparencyHandler := transparency.NewHandler(pool)
	// /fees publica los MISMOS topes que aplican los servicios, no una copia.
	planesPublicados := transparency.PlanesPublicados{Metas: topesMetas, Tarjetas: topesTarjetas}
	if cuotaAsistente != nil {
		planesPublicados.Asistente = &plans.Topes{
			Free: cuotaAsistente.LimiteDelPlan(plans.PlanFree),
			Plus: cuotaAsistente.LimiteDelPlan(plans.PlanPlus),
			Pro:  cuotaAsistente.LimiteDelPlan(plans.PlanPro),
		}
	}
	transparencyHandler.SetPlanes(planesPublicados)
	transparencyHandler.SetComprasCriptoEnPausa(comprasCriptoEnPausa)

	marketplaceHandler := marketplace.NewHandler(marketplaceService)
	loyaltyHandler := loyalty.NewHandler(loyaltyService)
	// El capital propio de la empresa, por moneda, para el panel de
	// administracion. Solo lee el libro.
	capitalHandler := capital.NewHandler(capital.NewRepository(pool))
	qrHandler := qrpayment.NewHandler(qrService)
	splitHandler := splitpay.NewHandler(splitService)
	// El titular de la tarjeta es el nombre de la persona, el de su perfil.
	cardsHandler := cards.NewHandler(cardsService).ConNombreDe(func(ctx context.Context, userID string) (string, error) {
		u, err := userRepo.FindByID(ctx, userID)
		if err != nil {
			return "", err
		}
		return u.FirstName + " " + u.LastName, nil
	})
	fraudHandler := fraud.NewHandler(fraudService)
	countryHandler := country.NewHandler(countryService)
	budgetHandler := budget.NewHandler(budgetService)
	recurringHandler := recurring.NewHandler(recurringService)
	savingsHandler := savings.NewHandler(savingsService)
	plansHandler := plans.NewHandler(plansService)

	// ── WebSocket + price broadcaster ────────────────────────────────────
	ws.SetAllowedOrigins(cfg.CORS.Origins) // Origin allowlist for the WS handshake (CSWSH defense)
	wsHub := ws.NewHub(logger)
	go wsHub.Run()
	broadcaster := ws.NewPriceBroadcaster(wsHub, priceService, logger)
	go broadcaster.Start()

	// ── Notifications ────────────────────────────────────────────────────
	// Wire the hub so SendToUser also fans out live over /ws/notifications, in
	// addition to web-push delivery and history persistence.
	notifService.SetBroadcaster(wsHub)
	notifHandler := notification.NewHandler(notifService)

	// Bloquear una cuenta tambien corta sus sockets abiertos. El hub nace mucho
	// despues que el servicio de administracion, asi que se cablea aqui, igual
	// que el broadcaster de arriba.
	adminUsersService.SetDisconnector(wsHub)
	accountDeletionService.SetDisconnector(wsHub)

	// ── Reconciliation worker ────────────────────────────────────────────
	// Auto-fix snaps the wallets cache to the journal (source of truth) under
	// the same row lock the ledger uses. Drift above 1,000,000 CRC is alerted
	// but left for manual review — a gap that large signals a deeper bug.
	// Each periodic pass runs under a cluster-wide advisory lock so only one
	// instance surveys every wallet when the API is scaled horizontally.
	reconcileSvc := reconcile.NewService(pool, auditLogger, 1*time.Hour, logger,
		reconcile.WithAutoFix(100_000_000))
	reconcileCtx, reconcileCancel := context.WithCancel(context.Background())
	defer reconcileCancel()
	go reconcileSvc.Run(reconcileCtx)

	// ── Webhook dispatcher ───────────────────────────────────────────────
	webhookDispatcher := b2b.NewDispatcher(b2bRepo, b2bCipher, 15*time.Second, logger)
	dispatcherCtx, dispatcherCancel := context.WithCancel(context.Background())
	defer dispatcherCancel()
	go webhookDispatcher.Run(dispatcherCtx)

	// ── Payout settlement poller ─────────────────────────────────────────
	// Reconciles processing payouts against their rail: drives async
	// settlements to terminal and self-heals any payout that crashed between
	// its debit and its Send (Rail.Send is idempotent, so re-dispatch is safe).
	// Each tick runs under a cluster-wide advisory lock so only one instance
	// re-dispatches a batch when the API is scaled horizontally.
	payoutPoller := payout.NewPoller(payoutService, pool, 30*time.Second, logger)
	payoutPollerCtx, payoutPollerCancel := context.WithCancel(context.Background())
	defer payoutPollerCancel()
	go payoutPoller.Run(payoutPollerCtx)

	// ── Escrow settlement poller ─────────────────────────────────────────
	// Re-drives any escrow agreement left in a terminal state with funds stuck
	// in SYSTEM:ESCROW (release/refund posting failed and its revert also
	// failed). Re-posting is idempotent, so a settled agreement is a no-op.
	// Each tick runs under a cluster-wide advisory lock so only one instance
	// re-drives a batch when the API is scaled horizontally.
	escrowPoller := escrow.NewPoller(escrowService, pool, 60*time.Second, logger)
	escrowPollerCtx, escrowPollerCancel := context.WithCancel(context.Background())
	defer escrowPollerCancel()
	go escrowPoller.Run(escrowPollerCtx)

	// ── Barrido de cuentas vencidas ──────────────────────────────────────
	// Bloquea las cuentas cuyo users.expires_at ya paso (demos) por el mismo
	// camino que un bloqueo manual: tx en BD, marca en Redis y corte de los
	// sockets abiertos. Cada tick corre bajo el lock de cluster para que, con
	// la API escalada, solo una instancia cierre un mismo lote.
	expiryPoller := adminusers.NewPoller(adminUsersService, pool, 60*time.Second, logger)
	expiryPollerCtx, expiryPollerCancel := context.WithCancel(context.Background())
	defer expiryPollerCancel()
	go expiryPoller.Run(expiryPollerCtx)

	// Cobros QR vencidos. Cosmetico para la correctitud —el reclamo ya filtra
	// por vencimiento dentro del asiento—, pero sin el la pantalla del cajero
	// muestra como "esperando pago" algo que ya no se puede pagar.
	// ── Barrido de la eliminacion de cuentas ─────────────────────────────
	// Cierra las cuentas cuyo dia 30 ya llego y desasocia lo conservado cuando
	// vence la conservacion legal. Bajo el lock de cluster, como los demas.
	accountDeletionPoller := accountdeletion.NewPoller(accountDeletionService, pool, 5*time.Minute, logger)
	accountDeletionPollerCtx, accountDeletionPollerCancel := context.WithCancel(context.Background())
	defer accountDeletionPollerCancel()
	go accountDeletionPoller.Run(accountDeletionPollerCtx)

	// ── Cuenta de revision de las tiendas ────────────────────────────────
	// Se enciende o se apaga segun REVIEW_ACCOUNT_USERNAME y
	// REVIEW_ACCOUNT_PASSWORD ANTES de atender a nadie: si el dueno borro la
	// contrasena, la cuenta ya no entra con esta version. Un fallo no frena el
	// arranque: el barrido vuelve a intentar cada medio minuto hasta que salga.
	// Despues, el mismo barrido la deja lista para la siguiente revision cuando
	// nadie la esta usando.
	reviewService := revision.NewService(pool, revision.Config{
		Usuario:    cfg.Server.ReviewUsername,
		Contrasena: cfg.Server.ReviewPassword,
	}, revision.Options{
		Libro:       ledgerEngine,
		Sesiones:    authRepo,
		Eliminacion: accountDeletionService,
		Ahorros:     savingsService,
		Acuerdos:    escrowService,
		Historial:   txService,
		AuditLogger: auditLogger,
		Logger:      logger,
	})
	reviewCtx, reviewCancel := context.WithTimeout(context.Background(), 30*time.Second)
	reviewAplicada, err := reviewService.AplicarConTurno(reviewCtx)
	reviewCancel()
	if err != nil {
		log.Printf("Warning: cuenta de revision: %v", err)
	}
	reviewPoller := revision.NewPoller(reviewService, 5*time.Minute, reviewAplicada && err == nil)
	reviewPollerCtx, reviewPollerCancel := context.WithCancel(context.Background())
	defer reviewPollerCancel()
	go reviewPoller.Run(reviewPollerCtx)

	qrChargePoller := qrpayment.NewPoller(qrService, pool, 60*time.Second, logger)
	qrChargePollerCtx, qrChargePollerCancel := context.WithCancel(context.Background())
	defer qrChargePollerCancel()
	go qrChargePoller.Run(qrChargePollerCtx)

	// Alertas de precio. Evalua contra los precios que el cache YA tiene y avisa
	// por el mismo servicio de notificaciones: historial, socket, web push y
	// telefonos. Cada vuelta corre bajo el lock de cluster, y cada alerta se
	// marca una sola vez.
	//
	// El cache lo llena el broadcaster del WebSocket, que solo corre mientras
	// alguien tiene la app abierta: sin nadie conectado el cache se vence y una
	// alerta no se cumpliria nunca. Por eso, con el cache vencido, el barrido se
	// permite UNA llamada al proveedor cada ALERTAS_REFRESCO_HORAS (~720 al mes
	// con el valor de fabrica, de las 10.000 de la clave Demo); 0 lo apaga.
	evaluadorAlertas := crypto.NuevoEvaluadorDeAlertas(cryptoRepo, priceService, notifService,
		pool, time.Minute, cfg.Cripto.RefrescoDeAlertas, logger)
	if refresco := evaluadorAlertas.RefrescoCada(); refresco > 0 {
		log.Printf("Alertas de precio: barrido cada 1m; refresco propio de precios cada %s (~%d llamadas al mes)",
			refresco, int64(30*24*time.Hour)/int64(refresco))
	} else {
		log.Println("Alertas de precio: barrido cada 1m; refresco propio apagado (ALERTAS_REFRESCO_HORAS=0): sin nadie con la app abierta, una alerta puede no cumplirse")
	}
	evaluadorAlertasCtx, evaluadorAlertasCancel := context.WithCancel(context.Background())
	defer evaluadorAlertasCancel()
	go evaluadorAlertas.Run(evaluadorAlertasCtx)

	// Router
	r := chi.NewRouter()

	// Global middleware
	r.Use(chimw.RequestID)
	// chimw.RealIP is deliberately NOT registered — this is the trusted-proxy
	// follow-up its old comment pointed at. It MUTATES r.RemoteAddr with
	// True-Client-IP / X-Real-IP / the leftmost X-Forwarded-For entry, all
	// client-controlled, which is why chi deprecated it (GHSA-3fxj-6jh8-hvhx).
	// Keeping it would poison the one value no client can forge, making every
	// CLIENT_IP_SOURCE below — including "peer" — spoofable, and letting an
	// attacker mint a fresh rate-limit key per request. The trust boundary now
	// lives in middleware.RequestIP, where it is explicit and configurable.
	r.Use(middleware.OtelRouteTag) // refine the otelhttp span name to the chi route
	r.Use(middleware.RequestTimeout(30 * time.Second))
	r.Use(middleware.Logger)
	r.Use(chimw.Recoverer)
	r.Use(middleware.SecurityHeaders)
	r.Use(middleware.BodyLimit(1 << 20)) // 1MB
	// CORS va ANTES del limite de tasa. En el orden inverso, un 429 salia sin
	// Access-Control-Allow-Origin: el navegador lo reportaba como "bloqueado por
	// CORS" y la pantalla no podia leer RATE_LIMITED para decir "espera un
	// momento". Ademas cada preflight OPTIONS gastaba cupo del limite global. Las
	// cabeceras permitidas y por que importan estan en opcionesCORS (cors.go).
	r.Use(cors.Handler(opcionesCORS(cfg.CORS.Origins)))
	// El limite global cuenta POR USUARIO cuando la peticion trae sesion, y por
	// IP solo cuando no la trae.
	//
	// Contarlo todo por IP era el defecto: 100 peticiones por minuto por
	// DIRECCION para TODA la API. Una oficina, el CGNAT de un operador movil o
	// dos personas en la misma casa comparten una sola direccion, asi que entre
	// todas agotaban un cupo pensado para una y la app respondia 429 a todas con
	// uso perfectamente normal.
	//
	// 300/min por USUARIO: el arranque de la app dispara ~9 llamadas
	// autenticadas y navegar entre pantallas suma unas pocas mas; ni la rafaga
	// mas cargada de una persona se acerca. Ademas el grupo protegido ya lleva
	// su propio UserRateLimit de 200/min, que es el que de verdad le da forma al
	// consumo de una sesion: este queda por encima, como red de ultima
	// instancia, y cubre tambien lo autenticado que no pasa por ese grupo. 5
	// peticiones por segundo sostenidas desde una sola cuenta ya no las hace
	// ninguna pantalla.
	//
	// 300/min por IP para lo ANONIMO: por cliente son unas 6 peticiones al abrir
	// la app (renovar sesion, precios, paises, tipos de cambio, version,
	// transparencia), asi que absorbe a unas 50 personas arrancando en el mismo
	// minuto detras del mismo NAT. La defensa real de las rutas sensibles no es
	// esta: login, registro y recuperacion llevan su propia ventana de 60/min y
	// el bloqueo POR CUENTA a los 5 intentos, y renovar sesion la suya de
	// 120/min. Esta es solo la red gruesa contra un abuso masivo.
	//
	// /health queda fuera del limite global y lleva el suyo propio, abajo. Con
	// CLIENT_IP_SOURCE=cf-connecting-ip, el trafico que no pasa por Cloudflare
	// -la sonda de la plataforma, los monitores de uptime, las sondas internas-
	// no trae esa cabecera y cae al respaldo: todo eso comparte UNA sola clave.
	// Si esa ventana se llenaba, el propio health check empezaba a recibir 429 y
	// la plataforma leia como caido un servicio que estaba sano.
	r.Use(middleware.RateLimitExcept(
		middleware.RateLimitGlobal(redisClient, middleware.UsuarioDelToken(jwtManager), 300, 300, time.Minute),
		"/health"))

	// diagnosticoDeCripto junta la foto del feed de precios con la ultima vez
	// que el barrido comparo alertas contra un precio vigente. Van juntas
	// porque una explica a la otra: el feed puede estar sano y el barrido
	// llevar horas sin poder revisar nada (cache vencido, refresco propio
	// apagado), y desde afuera eso se veia igual que todo en orden.
	diagnosticoDeCripto := func() crypto.Diagnostics {
		d := priceService.Diagnostics()
		if ultima := evaluadorAlertas.UltimaRevision(); !ultima.IsZero() {
			d.UltimaRevisionDeAlertas = ultima.UTC().Format(time.RFC3339)
		}
		return d
	}

	// Limite propio y holgado: eximir del global no es abrir la puerta. Cada
	// consulta hace un ping a la base y a Redis, asi que sigue habiendo techo,
	// pero en su propia clave (`ratelimit:health:`), sin consumir la del resto.
	healthHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		dbOk := "ok"
		if err := pool.Ping(r.Context()); err != nil {
			dbOk = "error"
		}
		redisOk := "ok"
		if err := redisClient.Ping(r.Context()).Err(); err != nil {
			redisOk = "error"
		}
		status := "ok"
		httpStatus := http.StatusOK
		if dbOk != "ok" || redisOk != "ok" {
			status = "degraded"
			httpStatus = http.StatusServiceUnavailable
		}
		w.WriteHeader(httpStatus)
		// El cuerpo lo arma internal/salud, que es lo MISMO que valida la
		// prueba de contrato: un campo nuevo no puede salir sin pasar por el
		// esquema. Ver el paquete para por que.
		//
		// version: la del repositorio de la que salio este binario, no un
		// "1.0.0" fijo. Es lo que permite confirmar un despliegue sin inventar
		// marcadores de comportamiento.
		_, _ = w.Write(salud.Cuerpo{
			Status:              status,
			Version:             buildinfo.Version,
			Environment:         cfg.Server.Environment,
			Services:            salud.Servicios{Database: dbOk, Redis: redisOk},
			WebsocketClients:    wsHub.ClientCount(),
			LastDriftCRC:        reconcileSvc.LastDriftCRC(),
			DiasDeParticiones:   particionesSvc.DiasDeMargen(time.Now()),
			AuditoriaDescartada: auditLogger.Descartados(),
			CryptoPrices:        diagnosticoDeCripto(),
			TipoDeCambio:        tipoDeCambio.Diagnostico(),
		}.JSON())
	}
	r.With(middleware.RateLimitKeyed(redisClient, middleware.PrefijoLimiteSalud, 600, time.Minute)).Get("/health", healthHandler)

	// /metrics exposes internal counters (incl. ledger drift). Optionally gate it
	// behind METRICS_TOKEN; left open when unset so Prometheus scraping works
	// out of the box.
	r.Get("/metrics", metricsAuth(os.Getenv("METRICS_TOKEN"), middleware.MetricsHandler))
	// /metrics/client-ip echoes the addressing headers exactly as the proxy
	// chain delivers them, plus what RequestIP resolves under the current
	// CLIENT_IP_SOURCE. It exists so the operator can pick the trust boundary
	// from evidence instead of guessing (a wrong choice collapses every user
	// onto a handful of rate-limit keys). Same gate as /metrics.
	r.Get("/metrics/client-ip", metricsAuth(os.Getenv("METRICS_TOKEN"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// json.Encoder escapes the client-supplied header values, so echoing
		// them back cannot inject into the response.
		_ = json.NewEncoder(w).Encode(map[string]string{
			"remote_addr":      r.RemoteAddr,
			"x_forwarded_for":  r.Header.Get("X-Forwarded-For"),
			"cf_connecting_ip": r.Header.Get("CF-Connecting-IP"),
			"true_client_ip":   r.Header.Get("True-Client-IP"),
			"x_real_ip":        r.Header.Get("X-Real-IP"),
			"client_ip_source": os.Getenv("CLIENT_IP_SOURCE"),
			"resolved_ip":      middleware.RequestIP(r),
		})
	}))
	docs.Montar(r, cfg.Server.Environment)

	r.Get("/ws/prices", func(w http.ResponseWriter, r *http.Request) {
		ws.ServeWs(wsHub, logger, w, r)
	})

	// Per-user real-time channel. The client authenticates over the socket with
	// its access token (validated + session-checked like the REST API); the
	// notification service then fans deliveries here via the hub.
	r.Get("/ws/notifications", func(w http.ResponseWriter, r *http.Request) {
		ws.ServeWsAuthenticated(wsHub, logger, jwtManager, authRepo, w, r)
	})

	r.Route("/api/v1", func(r chi.Router) {
		// ─────────────────────────────────────────────────────────────
		// Public + transparency
		// ─────────────────────────────────────────────────────────────
		r.Group(func(r chi.Router) {
			// Public data
			r.Get("/crypto/prices", cryptoHandler.GetPrices)
			r.Get("/countries", countryHandler.GetCountries)
			r.Get("/exchange-rates", countryHandler.GetExchangeRates)
			// Ultima version del APK publicada: la app instalada la consulta
			// para ofrecer actualizarse sola (sin tienda de por medio).
			r.Get("/app/version", appversion.NewHandler().GetLatest)

			// Public transparency endpoints
			r.Get("/transparency/proof-of-reserves", transparencyHandler.ProofOfReserves)
			r.Get("/transparency/fees", transparencyHandler.Fees)
		})

		// ─────────────────────────────────────────────────────────────
		// Auth endpoints — tighter rate limit, lockout for login.
		// ─────────────────────────────────────────────────────────────
		// Session refresh vive en SU PROPIO bucket, aparte del limite estricto
		// del login. Se llama en cada carga de pagina (restaurar sesion desde la
		// cookie) y en cada 401 (rotacion de token); al arrancar, syncAllData
		// dispara ~9 llamadas autenticadas que, si el access token aun no esta
		// listo, disparan varios refresh en paralelo. Compartiendo el bucket de
		// 20/min del login, eso agotaba el limite y el 429 deslogueaba una sesion
		// perfectamente valida: el usuario caia al login y no veia nada suyo.
		// Refresh NO es blanco de fuerza bruta: el refresh token es el secreto y
		// su reuso se detecta y revoca toda la familia. Clave y limite propios.
		r.Group(func(r chi.Router) {
			r.Use(middleware.RateLimitKeyed(redisClient, middleware.PrefijoLimiteRefresh, 120, time.Minute))
			r.Post("/auth/refresh", authHandler.RefreshToken)
		})

		r.Group(func(r chi.Router) {
			// 60/min/IP para login/registro/reset. Subido de 20 a pedido del
			// dueno: en un demo con varias personas sobre el MISMO WiFi (una
			// oficina, los testers de Play Console) 20 logins/min entre todos
			// bloqueaba la plataforma entera. La defensa real contra fuerza
			// bruta es el lockout POR CUENTA (5 intentos); el limite por IP es
			// solo el tope de abuso masivo.
			//
			// Con su PROPIO prefijo: con el del limite global (RateLimit) cada
			// intento contaba dos veces en el mismo contador, y el login se
			// bloqueaba en cuanto la IP llevaba 60 peticiones de cualquier tipo
			// en el minuto, aunque nadie hubiera intentado entrar.
			r.Use(middleware.RateLimitKeyed(redisClient, middleware.PrefijoLimiteAcceso, 60, time.Minute))
			r.With(middleware.AccountLockoutCheck(lockoutStore, 5)).
				Post("/auth/login", authHandler.Login)
			r.Post("/auth/register", authHandler.Register)
			r.Post("/auth/register/otp/send", authHandler.RegisterSendOTP)
			r.Post("/auth/register/otp/verify", authHandler.RegisterVerifyOTP)
			r.Post("/auth/forgot-password", authHandler.ForgotPassword)
			r.Post("/auth/reset-password", authHandler.ResetPassword)
			// Eliminacion de cuenta desde la pagina web, para quien ya no tiene la
			// app. Mismo limite por IP que el resto de lo anonimo; el tope por
			// contacto (un codigo por minuto) lo pone el servicio.
			r.Post("/public/account-deletion-requests", accountDeletionHandler.Solicitar)
			r.Post("/public/account-deletion-requests/verify", accountDeletionHandler.Verificar)
		})

		// ─────────────────────────────────────────────────────────────
		// Protected routes
		// ─────────────────────────────────────────────────────────────
		r.Group(func(r chi.Router) {
			r.Use(middleware.AuthWithSessionCheck(jwtManager, authRepo))
			// Cuenta bloqueada por un administrador: 403 ACCOUNT_BLOCKED en toda
			// peticion autenticada (la marca vive en Redis; la BD ya revoco las
			// sesiones, asi que sin marca igual cae como SESSION_REVOKED).
			r.Use(middleware.RejectBlocked(authRepo))
			r.Use(middleware.UserRateLimit(redisClient, 200, time.Minute))

			// Auth
			r.Post("/auth/logout", authHandler.Logout)
			// La persona acaba de actuar: lo unico que mantiene viva la sesion
			// ante el cierre por inactividad (JWT_IDLE_MINUTES).
			r.Post("/auth/activity", authHandler.RegistrarActividad)
			// Los dispositivos con sesion abierta, y el poder de cerrarlos:
			// uno solo, o todos los demas.
			r.Get("/auth/sessions", authHandler.Sessions)
			r.Post("/auth/sessions/revoke-others", authHandler.RevokeOtherSessions)
			r.Post("/auth/sessions/{id}/revoke", authHandler.RevokeSession)
			r.Post("/auth/change-password", authHandler.ChangePassword)

			// MFA
			r.Post("/mfa/issue", mfaHandler.Issue)
			r.Post("/mfa/verify", mfaHandler.Verify)
			// MFA — TOTP authenticator app
			r.Get("/mfa/totp/status", mfaHandler.TOTPStatus)
			r.Post("/mfa/totp/enroll", mfaHandler.TOTPEnroll)
			r.Post("/mfa/totp/confirm", mfaHandler.TOTPConfirm)
			r.Post("/mfa/totp/verify", mfaHandler.TOTPVerify)
			r.Post("/mfa/totp/disable", mfaHandler.TOTPDisable)

			// User
			r.Get("/users/me", userHandler.GetProfile)
			r.Patch("/users/me", userHandler.UpdateProfile)
			// Eliminar la cuenta. El preflight dice que hay que resolver antes; el
			// POST reautentica con la contrasena (y el autenticador si lo hay).
			r.Get("/users/me/delete-account/preflight", accountDeletionHandler.Preflight)
			r.Post("/users/me/delete-account", accountDeletionHandler.Eliminar)
			r.Put("/users/me/language", userHandler.SetLanguage)

			// KYC
			r.Get("/kyc/status", kycHandler.GetStatus)
			r.Post("/kyc/submit", kycHandler.Submit)
			r.Post("/kyc/verify-identity", kycHandler.VerifyIdentity)

			// Business cedula lookup (prefills merchant sign-up). Unlike the
			// routes above it reads a cedula supplied by the caller, so it gets
			// a much tighter per-user budget: enough to fill a form, far too
			// little to enumerate the registry.
			r.Group(func(r chi.Router) {
				r.Use(middleware.UserRateLimit(redisClient, 10, time.Minute))
				r.Post("/kyc/business-lookup", kycHandler.LookupBusinessCedula)
			})

			// Wallet
			r.Get("/wallets/me", walletHandler.GetWallet)
			r.Get("/wallets/me/balance", walletHandler.GetBalance)

			// Transactions
			r.Post("/transactions", txHandler.Create)
			r.Get("/transactions", txHandler.List)
			r.Get("/transactions/summary", txHandler.Summary)
			r.Get("/transactions/{id}", txHandler.Get)

			// B2B platform management (API keys + webhooks)
			r.Post("/b2b/keys", b2bHandler.CreateKey)
			r.Get("/b2b/keys", b2bHandler.ListKeys)
			r.Delete("/b2b/keys/{id}", b2bHandler.RevokeKey)
			r.Post("/b2b/webhooks", b2bHandler.CreateWebhook)
			r.Get("/b2b/webhooks", b2bHandler.ListWebhooks)
			r.Delete("/b2b/webhooks/{id}", b2bHandler.DeleteWebhook)
			r.Get("/b2b/webhooks/{id}/deliveries", b2bHandler.ListDeliveries)

			// Escrow
			r.Post("/escrow", escrowHandler.Create)
			r.Get("/escrow", escrowHandler.List)
			r.Get("/escrow/{id}", escrowHandler.Get)
			r.Post("/escrow/{id}/fund", escrowHandler.Fund)
			r.Post("/escrow/{id}/deliver", escrowHandler.Deliver)
			r.Post("/escrow/{id}/release", escrowHandler.Release)
			r.Post("/escrow/{id}/refund", escrowHandler.Refund)
			r.Post("/escrow/{id}/dispute", escrowHandler.Dispute)
			r.Post("/escrow/{id}/cancel", escrowHandler.Cancel)

			// Conversational assistant (read-only).
			r.Get("/assistant/status", assistantHandler.Status)
			r.Post("/assistant/chat", assistantHandler.Chat)
			r.Get("/assistant/conversations", assistantHandler.ListConversations)
			r.Post("/assistant/conversations", assistantHandler.CreateConversation)
			r.Get("/assistant/conversations/{id}", assistantHandler.GetConversation)
			r.Delete("/assistant/conversations/{id}", assistantHandler.DeleteConversation)

			// Payouts — ledger-backed outbound payments over pluggable rails.
			r.Get("/payouts/rails", payoutHandler.Rails)
			r.Post("/payouts", payoutHandler.Create)
			r.Get("/payouts", payoutHandler.List)
			r.Get("/payouts/{id}", payoutHandler.Get)
			r.Post("/payouts/{id}/refresh", payoutHandler.Refresh)

			// SINPE
			r.Get("/sinpe/contacts", sinpeHandler.GetContacts)
			r.Post("/sinpe/contacts", sinpeHandler.AddContact)
			r.Get("/sinpe/history", sinpeHandler.GetHistory)
			r.Post("/sinpe/send", sinpeHandler.Send)
			// Nombre registrado de un telefono (para reconocer a quien se le paga con un
			// QR de contacto). Es un dato personal y la ruta deja preguntar por cualquier
			// numero: tope propio por minuto, por hora y por dia, ademas del general del
			// grupo. El tope va en la clave del contador (12, 40 y 100 no los usa ninguna
			// otra ruta): con el mismo numero que otra ruta compartirian el presupuesto.
			r.With(
				middleware.UserRateLimit(redisClient, 12, time.Minute),
				middleware.UserRateLimit(redisClient, 40, time.Hour),
				middleware.UserRateLimit(redisClient, 100, 24*time.Hour),
			).Post("/sinpe/recipient", sinpeHandler.LookupRecipient)

			// Services & Payments
			r.Post("/services/pay-bill", paymentHandler.PayBill)
			r.Post("/services/recharge", paymentHandler.Recharge)
			r.Get("/services/providers", paymentHandler.GetProviders)
			r.Get("/services/saved", paymentHandler.GetSavedServices)
			r.Post("/services/saved", paymentHandler.AddSavedService)
			r.Get("/services/history", paymentHandler.GetPaymentHistory)

			// Crypto
			r.Get("/crypto/availability", cryptoHandler.GetAvailability)
			r.Get("/crypto/assets", cryptoHandler.GetAssets)
			r.Get("/crypto/transactions", cryptoHandler.GetTransactions)
			r.Post("/crypto/buy", cryptoHandler.Buy)
			r.Post("/crypto/sell", cryptoHandler.Sell)
			r.Post("/crypto/convert", cryptoHandler.Convert)
			// Enviar cripto a otra persona de KiramoPay. La vista previa va por
			// POST y no por GET porque lleva el QR escaneado en el cuerpo: un
			// codigo que identifica a una persona no viaja en la URL, donde
			// queda escrito en cada log por el que pasa.
			r.Post("/crypto/send/preview", cryptoHandler.PreviewSend)
			r.Post("/crypto/send", cryptoHandler.Send)
			r.Get("/crypto/staking", cryptoHandler.GetStakingPositions)
			r.Post("/crypto/staking", cryptoHandler.Stake)
			r.Delete("/crypto/staking/{id}", cryptoHandler.Unstake)
			r.Get("/crypto/alerts", cryptoHandler.GetPriceAlerts)
			r.Post("/crypto/alerts", cryptoHandler.AddPriceAlert)
			r.Delete("/crypto/alerts/{id}", cryptoHandler.RemovePriceAlert)

			// Marketplace
			r.Get("/marketplace/availability", marketplaceHandler.Availability)
			r.Get("/marketplace/partners", marketplaceHandler.GetPartners)
			r.Post("/marketplace/connect", marketplaceHandler.ConnectPartner)
			r.Delete("/marketplace/connect/{code}", marketplaceHandler.DisconnectPartner)
			r.Post("/marketplace/rides", marketplaceHandler.CreateRideRequest)
			r.Get("/marketplace/rides", marketplaceHandler.ListRides)
			r.Get("/marketplace/rides/{id}", marketplaceHandler.GetRideRequest)
			r.Patch("/marketplace/rides/{id}", marketplaceHandler.UpdateRideStatus)
			r.Post("/marketplace/rides/{id}/confirm", marketplaceHandler.ConfirmRide)
			r.Post("/marketplace/food-orders", marketplaceHandler.CreateFoodOrder)
			r.Get("/marketplace/food-orders", marketplaceHandler.ListFoodOrders)
			r.Get("/marketplace/food-orders/{id}", marketplaceHandler.GetFoodOrder)
			r.Patch("/marketplace/food-orders/{id}", marketplaceHandler.UpdateFoodOrderStatus)

			// Loyalty
			r.Get("/loyalty/account", loyaltyHandler.GetAccount)
			r.Get("/loyalty/transactions", loyaltyHandler.GetTransactions)
			// No client-facing earn endpoint: points must be issued server-side
			// from real captured margin (QR commission / FX spread), never from
			// client-reported amounts. The referral bonus follows the same rule:
			// the server credits it after a verified registration with a valid
			// invitation code (auth.Register -> loyalty.RewardReferral); this
			// route only reads the summary.
			r.Get("/loyalty/referrals", loyaltyHandler.GetReferrals)
			r.Get("/loyalty/rewards", loyaltyHandler.GetRewards)
			r.Post("/loyalty/redeem", loyaltyHandler.RedeemReward)
			r.Get("/loyalty/redemptions", loyaltyHandler.GetRedemptions)
			r.Get("/loyalty/cashback-rules", loyaltyHandler.GetCashbackRules)

			// QR
			r.Post("/qr/merchant", qrHandler.RegisterMerchant)
			r.Get("/qr/merchants", qrHandler.GetMerchants)
			r.Patch("/qr/merchants/{id}", qrHandler.UpdateMerchant)
			// Cierre logico del comercio: la fila se marca, nunca se borra.
			r.Post("/qr/merchants/{id}/close", qrHandler.CloseMerchant)
			r.Get("/qr/merchants/{id}/balance", qrHandler.GetMerchantBalance)
			r.Post("/qr/merchants/{id}/withdraw", qrHandler.WithdrawMerchant)
			r.Get("/qr/merchants/{id}/payments", qrHandler.GetMerchantPayments)
			// Interfaz del comercio: totales de cada dia, retiros y el resumen por
			// periodo (hoy, 7 dias, mes y mes anterior).
			r.Get("/qr/merchants/{id}/payments/daily", qrHandler.GetMerchantDailyTotals)
			r.Get("/qr/merchants/{id}/withdrawals", qrHandler.GetMerchantWithdrawals)
			r.Get("/qr/merchants/{id}/summary", qrHandler.GetMerchantSummary)
			r.Get("/qr/merchants/{id}/report", qrHandler.GetMerchantReport)
			// Exportacion del reporte: plan analitica del comercio.
			r.Get("/qr/merchants/{id}/report.csv", qrHandler.GetMerchantReportCSV)
			r.Get("/qr/merchants/{id}/staff", qrHandler.ListStaff)
			r.Post("/qr/merchants/{id}/staff", qrHandler.AddStaff)
			r.Put("/qr/merchants/{id}/staff/{staffID}", qrHandler.UpdateStaff)
			r.Delete("/qr/merchants/{id}/staff/{staffID}", qrHandler.RevokeStaff)
			r.Get("/qr/merchants/{id}/locations", qrHandler.ListLocations)
			r.Post("/qr/merchants/{id}/locations", qrHandler.CreateLocation)
			r.Put("/qr/merchants/{id}/locations/{locationID}", qrHandler.UpdateLocation)
			r.Get("/qr/merchants/{id}/catalog", qrHandler.ListCatalog)
			r.Post("/qr/merchants/{id}/catalog", qrHandler.CreateCatalogItem)
			r.Put("/qr/merchants/{id}/catalog/{itemID}", qrHandler.UpdateCatalogItem)
			r.Delete("/qr/merchants/{id}/catalog/{itemID}", qrHandler.DeleteCatalogItem)
			// POST /qr/codes se CONSERVA como ruta de compatibilidad: enruta
			// por monto para que una aplicacion vieja siga cobrando. Ver
			// qrpayment.CreateQRCode.
			r.Post("/qr/codes", qrHandler.CreateQRCode)
			r.Get("/qr/codes", qrHandler.GetUserQRCodes)
			r.Post("/qr/pay", qrHandler.ScanAndPay)
			r.Get("/qr/history", qrHandler.GetPaymentHistory)

			// El QR reciclable: identidad permanente por un lado, cobros por
			// el otro.
			r.Get("/qr/codes/me", qrHandler.GetMyCode)
			r.Post("/qr/codes/{id}/revoke", qrHandler.RevokeCode)
			r.Get("/qr/merchants/{id}/code", qrHandler.GetMerchantCode)
			r.Post("/qr/resolve", qrHandler.ResolveQR)
			r.Post("/qr/charges", qrHandler.CreateCharge)
			r.Get("/qr/charges", qrHandler.ListCharges)
			r.Get("/qr/charges/{id}", qrHandler.GetChargeStatus)
			r.Delete("/qr/charges/{id}", qrHandler.CancelCharge)
			// Cobro con Lightning en la billetera propia del comercio.
			r.Post("/qr/charges/{id}/lightning", qrHandler.CreateChargeLightning)
			r.Get("/qr/merchants/{id}/payment-methods", qrHandler.GetPaymentMethods)
			r.Put("/qr/merchants/{id}/payment-methods", qrHandler.PutPaymentMethods)
			r.Get("/qr/merchants/{id}/lightning-sales", qrHandler.GetLightningSales)

			// Splits
			r.Post("/splits", splitHandler.CreateSplit)
			r.Get("/splits", splitHandler.ListSplits)
			r.Get("/splits/{id}", splitHandler.GetSplit)
			r.Post("/splits/{id}/pay", splitHandler.PayShare)
			r.Post("/splits/{id}/decline", splitHandler.DeclineShare)
			r.Delete("/splits/{id}", splitHandler.CancelSplit)

			// Cards
			r.Post("/cards", cardsHandler.CreateCard)
			r.Get("/cards", cardsHandler.GetCards)
			r.Get("/cards/{id}", cardsHandler.GetCard)
			r.Post("/cards/{id}/freeze", cardsHandler.FreezeCard)
			r.Delete("/cards/{id}", cardsHandler.CancelCard)
			r.Patch("/cards/{id}/limits", cardsHandler.UpdateLimits)
			r.Get("/cards/{id}/transactions", cardsHandler.GetCardTransactions)

			// Fraud
			r.Get("/fraud/profile", fraudHandler.GetRiskProfile)
			r.Get("/fraud/assessments", fraudHandler.GetUserAssessments)
			r.Post("/fraud/assess", fraudHandler.AssessTransaction)

			// Country
			r.Get("/country/wallets", countryHandler.GetUserWallets)
			r.Post("/country/wallets/{code}", countryHandler.CreateWallet)
			r.Post("/country/convert", countryHandler.ConvertCurrency)
			r.Post("/country/transfer", countryHandler.SendCrossBorder)
			r.Get("/country/transfers", countryHandler.GetTransferHistory)
			r.Get("/country/transfers/{id}", countryHandler.GetTransfer)

			// Push
			// La clave publica la da el servidor: una sola fuente, y sin
			// claves VAPID la pantalla no ofrece activar avisos.
			r.Get("/push/public-key", notifHandler.ClavePublica)
			r.Post("/push/subscribe", notifHandler.Subscribe)
			r.Delete("/push/unsubscribe", notifHandler.Unsubscribe)
			// La misma baja por POST: el cliente HTTP de la app no manda cuerpo
			// en un DELETE, y la baja necesita el endpoint.
			r.Post("/push/unsubscribe", notifHandler.Unsubscribe)
			// Avisos de la app instalada (FCM): la WebView no tiene Push API.
			r.Get("/push/nativo", notifHandler.EstadoNativo)
			r.Post("/push/dispositivos", notifHandler.RegistrarDispositivo)
			r.Post("/push/dispositivos/baja", notifHandler.OlvidarDispositivo)
			notification.MontarHistorial(r, notifHandler)

			// Budgets
			r.Get("/budgets", budgetHandler.List)
			r.Post("/budgets", budgetHandler.Create)
			r.Patch("/budgets/{id}", budgetHandler.Update)
			r.Delete("/budgets/{id}", budgetHandler.Delete)
			r.Post("/budgets/reset", budgetHandler.ResetAll)

			// Recurring
			r.Get("/recurring", recurringHandler.List)
			r.Post("/recurring", recurringHandler.Create)
			r.Patch("/recurring/{id}", recurringHandler.Update)
			r.Delete("/recurring/{id}", recurringHandler.Delete)
			r.Post("/recurring/{id}/toggle", recurringHandler.Toggle)
			r.Post("/recurring/{id}/mark-paid", recurringHandler.MarkPaid)

			// Savings goals (deposit/withdraw move money via the ledger)
			r.Get("/savings/goals", savingsHandler.List)
			r.Post("/savings/goals", savingsHandler.Create)
			r.Delete("/savings/goals/{id}", savingsHandler.Delete)
			r.Post("/savings/goals/{id}/deposit", savingsHandler.Deposit)
			r.Post("/savings/goals/{id}/withdraw", savingsHandler.Withdraw)

			// Interes en un plan de pago. NO es una suscripcion: no hay cobro
			// detras, solo queda anotado quien lo quiere.
			r.Post("/plans/interest", plansHandler.RegisterInterest)

			// ─────────────────────────────────────────────────────────
			// Admin-only routes — gated on role = 'admin'.
			// ─────────────────────────────────────────────────────────
			r.Group(func(r chi.Router) {
				r.Use(middleware.RequireAdmin(userRepo))
				// Y solo con el token vigente de una sesion abierta: uno que ya
				// roto, o de una sesion revocada, no abre el panel.
				r.Use(middleware.RequireLiveSession(authRepo))

				// KYC review
				r.Post("/admin/kyc/{id}/decision", kycHandler.Decide)

				// Merchant verification (light KYC review)
				r.Get("/admin/merchants/pending", qrHandler.ListPendingMerchants)
				r.Post("/admin/merchants/{id}/approve", qrHandler.ApproveMerchant)
				r.Post("/admin/merchants/{id}/reject", qrHandler.RejectMerchant)
				r.Patch("/admin/merchants/{id}/commission", qrHandler.SetCommission)
				// Plan del comercio (base|analitica) asignado a mano mientras no
				// exista cobro. Auditado con riesgo alto.
				r.Patch("/admin/merchants/{id}/plan", qrHandler.SetMerchantPlan)
				// Todos los comercios, cerrados incluidos, y el cierre con motivo.
				r.Get("/admin/merchants", qrHandler.AdminListMerchants)
				r.Post("/admin/merchants/{id}/close", qrHandler.AdminCloseMerchant)

				// El rastro de auditoria. Se escribia desde el arranque del
				// proyecto y NO habia una sola ruta para leerlo: para SUGEF
				// 13-19 eso es como no tenerlo.
				r.Get("/admin/audit", auditHandler.Listar)

				// El fondo de promociones del que sale el cashback de puntos
				// (migracion 066). Fondearlo SUBE LA RESERVA PUBLICADA: tiene
				// que corresponder a un deposito real.
				r.Get("/admin/promociones", loyaltyHandler.Promociones)
				r.Post("/admin/promociones/fondos", loyaltyHandler.FondearPromociones)

				// El capital propio de la empresa (migracion 087): puede quedar
				// en negativo sin frenar nada, y el panel dice cuanto falta por
				// moneda. Solo lectura del libro.
				r.Get("/admin/capital", capitalHandler.Saldos)

				// UIF / AML reporting queue
				r.Get("/admin/uif/reports", uifHandler.ListReports)
				r.Post("/admin/uif/reports/{id}/review", uifHandler.Review)

				// La cola de disputas del escrow. Hasta ahora la UNICA ruta
				// admin era la de resolver, y las dos de lectura estan
				// acotadas a las partes del acuerdo: quien tenia que arbitrar
				// no podia listar el caso ni leerlo, asi que la plata quedaba
				// congelada en SYSTEM:ESCROW sin que nadie pudiera ubicarla.
				r.Get("/admin/escrow", escrowHandler.ListarAdmin)
				r.Get("/admin/escrow/{id}", escrowHandler.ObtenerAdmin)
				r.Post("/admin/escrow/{id}/resolve", escrowHandler.Resolve)

				// Fraud

				r.Get("/admin/fraud/alerts", fraudHandler.GetOpenAlerts)
				r.Patch("/admin/fraud/alerts/{id}", fraudHandler.ResolveAlert)
				r.Post("/admin/fraud/restrict/{userId}", fraudHandler.RestrictUser)

				// Reconciliation on-demand
				r.Post("/admin/reconcile", func(w http.ResponseWriter, r *http.Request) {
					rpt, err := reconcileSvc.RunOnce(r.Context())
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"wallets_total":%d,"wallets_bad":%d,"drift_crc":%d,"drift_usd":%d,"duration_ms":%d}`,
						rpt.WalletsTotal, rpt.WalletsBad, rpt.DriftCRC, rpt.DriftUSD,
						rpt.FinishedAt.Sub(rpt.StartedAt).Milliseconds())
				})

				// Gestion de cuentas: busqueda con PII enmascarada y bloqueo
				// remoto. Presupuesto propio y corto por administrador: la
				// busqueda resuelve identificadores a personas, y 30/min alcanza
				// para operar sin servir de enumerador.
				r.Group(func(r chi.Router) {
					r.Use(middleware.UserRateLimit(redisClient, 30, time.Minute))
					r.Post("/admin/users/search", adminUsersHandler.Search)
					r.Get("/admin/users/blocked", adminUsersHandler.ListBlocked)
					r.Get("/admin/users/{id}", adminUsersHandler.Get)
					r.Post("/admin/users/{id}/block", adminUsersHandler.Block)
					r.Post("/admin/users/{id}/unblock", adminUsersHandler.Unblock)
					r.Post("/admin/users/{id}/expiry", adminUsersHandler.SetExpiry)
					// Plan personal (free|plus|pro) asignado a mano para pilotos
					// mientras no exista cobro. Auditado con riesgo alto.
					r.Patch("/admin/users/{id}/plan", plansHandler.AsignarPlan)
					// Cerrar sesiones sin bloquear la cuenta: cuando se
					// sospecha de un dispositivo, no de la persona.
					r.Get("/admin/users/{id}/sessions", adminUsersHandler.Sessions)
					r.Post("/admin/users/{id}/sessions/revoke-all", adminUsersHandler.RevokeAllSessions)
					r.Post("/admin/users/{id}/sessions/{sid}/revoke", adminUsersHandler.RevokeSession)
					// Lo que se le hizo a la cuenta (bloqueos, sesiones
					// cerradas, vencimiento, plan), leido del rastro.
					r.Get("/admin/users/{id}/history", adminUsersHandler.History)
					// Cola de solicitudes de eliminacion hechas desde la web: ya
					// verificadas, esperando a que una persona las atienda.
					r.Get("/admin/account-deletion-requests", accountDeletionHandler.ListarSolicitudes)
					r.Post("/admin/account-deletion-requests/{id}/process", accountDeletionHandler.Procesar)
					r.Post("/admin/account-deletion-requests/{id}/reject", accountDeletionHandler.Rechazar)
					// Respuestas escritas (Ley 8968) que no salieron solas: sin
					// a donde mandarlas o sin salir en 48 horas. Operaciones las
					// entrega por otra via y deja constancia.
					r.Get("/admin/account-deletion-responses", accountDeletionHandler.ListarRespuestas)
					// Las que ya salieron a un correo que nadie confirmo, de
					// los ultimos 30 dias: solo para leer.
					r.Get("/admin/account-deletion-responses/sent-unconfirmed", accountDeletionHandler.ListarEnviadasSinConfirmar)
					r.Post("/admin/account-deletion-responses/{id}/delivered", accountDeletionHandler.MarcarRespuestaEntregada)
					r.Post("/admin/account-deletion-responses/{id}/contact", accountDeletionHandler.VerContactoDeRespuesta)
				})

				// Lista de espera de los planes de pago, con la PII enmascarada.
				r.Get("/admin/plans/interest", plansHandler.List)
			})
		})
	})

	// ─────────────────────────────────────────────────────────────────────
	// Merchant API (B2B) — authenticated by API key, not JWT. The middleware
	// injects the key's owning user into the same context slot the JWT auth
	// uses, so the domain handlers work unchanged.
	// ─────────────────────────────────────────────────────────────────────
	r.Route("/api/b2b/v1", func(r chi.Router) {
		r.Use(b2b.APIKeyAuth(b2bService))
		r.Use(middleware.UserRateLimit(redisClient, 300, time.Minute))

		r.Get("/ping", b2bHandler.Ping)

		// Escrow, programmatic — read vs write gated by the key's scopes.
		r.Group(func(r chi.Router) {
			r.Use(b2b.RequireScope(b2b.ScopeEscrowRead))
			r.Get("/escrow", escrowHandler.List)
			r.Get("/escrow/{id}", escrowHandler.Get)
		})
		r.Group(func(r chi.Router) {
			r.Use(b2b.RequireScope(b2b.ScopeEscrowWrite))
			r.Post("/escrow", escrowHandler.Create)
			r.Post("/escrow/{id}/fund", escrowHandler.Fund)
			r.Post("/escrow/{id}/deliver", escrowHandler.Deliver)
			r.Post("/escrow/{id}/release", escrowHandler.Release)
			r.Post("/escrow/{id}/refund", escrowHandler.Refund)
			r.Post("/escrow/{id}/dispute", escrowHandler.Dispute)
			r.Post("/escrow/{id}/cancel", escrowHandler.Cancel)
		})

		// Payouts, programmatic — read vs write gated by the key's scopes.
		r.Group(func(r chi.Router) {
			r.Use(b2b.RequireScope(b2b.ScopePayoutRead))
			r.Get("/payouts", payoutHandler.List)
			r.Get("/payouts/{id}", payoutHandler.Get)
		})
		r.Group(func(r chi.Router) {
			r.Use(b2b.RequireScope(b2b.ScopePayoutWrite))
			r.Post("/payouts", payoutHandler.Create)
			r.Post("/payouts/{id}/refresh", payoutHandler.Refresh)
		})
	})

	// Wrap the router so every request gets a server span with W3C context
	// propagation. The OtelRouteTag middleware (added in the chi stack) refines
	// the span name to the matched route pattern (low cardinality).
	otelHandler := otelhttp.NewHandler(r, "http.server",
		otelhttp.WithSpanNameFormatter(func(_ string, req *http.Request) string {
			return req.Method
		}),
	)

	srv := &http.Server{
		Addr:           fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:        otelHandler,
		ReadTimeout:    cfg.Server.ReadTimeout,
		WriteTimeout:   cfg.Server.WriteTimeout,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	go func() {
		log.Printf("KiramoPay API starting on port %d (%s)", cfg.Server.Port, cfg.Server.Environment)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down server...")
	broadcaster.Stop()
	reconcileCancel()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("Server forced to shutdown: %v", err)
	}
	log.Println("Server stopped")
}
