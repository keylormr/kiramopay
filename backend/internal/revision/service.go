package revision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kiramopay/backend/internal/audit"
	"github.com/kiramopay/backend/internal/cluster"
	"github.com/kiramopay/backend/internal/escrow"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/savings"
	"github.com/kiramopay/backend/internal/transaction"
	"github.com/kiramopay/backend/pkg/hash"
	"github.com/kiramopay/backend/pkg/identifier"
	"github.com/kiramopay/backend/pkg/validator"
)

// motivoApagada es el motivo con el que este paquete bloquea la cuenta. Al
// encender solo se quita ESE bloqueo: si operaciones la bloqueo a mano por otra
// cosa, sigue bloqueada.
const motivoApagada = "cuenta de revision apagada"

// inactividad es cuanto espera la reposicion despues de la ultima senal de vida
// de una sesion. La app renueva la suya al menos cada quince minutos mientras se
// usa, y sin uso vence a los treinta: pasada una hora no hay nadie adentro.
const inactividad = time.Hour

const (
	// esperaDelTurno es cada cuanto se vuelve a pedir el turno que tiene otra
	// instancia. Lo suelta en cuanto termina de reponer, que son unas consultas.
	esperaDelTurno = 500 * time.Millisecond
	// reintentoDeAplicar es cada cuanto insiste el barrido mientras el arranque
	// no haya podido aplicar la configuracion.
	reintentoDeAplicar = 30 * time.Second
)

// Config son los valores que define el dueno en el servidor.
type Config struct {
	Usuario    string // REVIEW_ACCOUNT_USERNAME
	Contrasena string // REVIEW_ACCOUNT_PASSWORD
}

// Sesiones es lo que se usa de auth: bloquear, desbloquear y cambiar la
// contrasena, siempre cerrando las sesiones abiertas.
type Sesiones interface {
	BlockUserAndRevokeSessions(ctx context.Context, userID, reason, adminID string) (bool, int, error)
	UnblockUser(ctx context.Context, userID string) (bool, error)
	MarkUserBlocked(ctx context.Context, userID string) error
	ClearUserBlocked(ctx context.Context, userID string) error
	ChangePasswordAndRevokeSessions(ctx context.Context, userID, newHash string) error
}

// Eliminacion cancela una eliminacion de cuenta en curso.
type Eliminacion interface {
	Reactivar(ctx context.Context, userID string) (bool, error)
}

// Ahorros y Acuerdos son los dos lugares donde el dinero de prueba puede quedar
// guardado fuera de una billetera.
type Ahorros interface {
	List(ctx context.Context, userID string) ([]savings.Goal, error)
	Delete(ctx context.Context, userID, id string) error
}

type Acuerdos interface {
	List(ctx context.Context, viewerID string, limit int) ([]escrow.Agreement, error)
	Refund(ctx context.Context, callerID, id string) (*escrow.Agreement, error)
	Cancel(ctx context.Context, callerID, id string) (*escrow.Agreement, error)
}

// Historial anota un movimiento en la lista que ve la persona.
type Historial interface {
	RecordHistoryEnTx(ctx context.Context, tx pgx.Tx, userID, walletID string, req *transaction.CreateTransactionRequest) error
}

// Options son las piezas de los otros modulos.
type Options struct {
	Libro       *ledger.Engine
	Sesiones    Sesiones
	Eliminacion Eliminacion
	Ahorros     Ahorros
	Acuerdos    Acuerdos
	Historial   Historial
	AuditLogger *audit.Logger // opcional
	Logger      *slog.Logger  // opcional
}

// Service enciende, apaga y repone la cuenta de revision.
type Service struct {
	pool        *pgxpool.Pool
	cfg         Config
	o           Options
	log         *slog.Logger
	inactividad time.Duration
}

// NewService arma el servicio. El usuario se lleva a su forma canonica y a los
// dos valores se les quitan los espacios y saltos de linea de los extremos, que
// son el descuido tipico al pegarlos en el panel del servidor.
func NewService(pool *pgxpool.Pool, cfg Config, o Options) *Service {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		pool: pool,
		cfg: Config{
			Usuario:    identifier.CanonicalizarUsername(cfg.Usuario),
			Contrasena: strings.TrimSpace(cfg.Contrasena),
		},
		o: o, log: log, inactividad: inactividad,
	}
}

// encendida dice si la cuenta tiene que estar disponible, y si no, por que. Una
// configuracion a medias o invalida cuenta como apagada: es preferible que la
// tienda no pueda entrar a que quede abierta una cuenta que nadie quiso abrir.
func (c Config) encendida() (bool, string) {
	switch {
	case c.Usuario == "" && c.Contrasena == "":
		return false, ""
	case c.Usuario == "":
		return false, "falta REVIEW_ACCOUNT_USERNAME"
	case c.Contrasena == "":
		return false, "falta REVIEW_ACCOUNT_PASSWORD"
	case !identifier.ValidUsername(c.Usuario):
		return false, "REVIEW_ACCOUNT_USERNAME no sirve como nombre de usuario: de 3 a 20 caracteres, empieza por letra, sin espacios, y no puede empezar por kiramo ni ser un nombre reservado"
	}
	if err := validator.ValidatePassword(c.Contrasena); err != nil {
		return false, "REVIEW_ACCOUNT_PASSWORD no cumple las reglas de contrasena de la app: " + err.Message
	}
	return true, ""
}

// AplicarConTurno es Aplicar con el turno de cluster, para que dos instancias no
// lo hagan a la vez. Si lo tiene otra, lo espera hasta que venza ctx: puede ser
// la que se esta yendo, reponiendo la cuenta con la configuracion vieja. false
// sin error: no se desocupo a tiempo.
func (s *Service) AplicarConTurno(ctx context.Context) (bool, error) {
	for {
		aplicada, err := cluster.TryRunExclusive(ctx, s.pool, cluster.KeyReviewAccount, s.Aplicar)
		if aplicada || err != nil {
			return aplicada, err
		}
		select {
		case <-ctx.Done():
			return false, nil
		case <-time.After(esperaDelTurno):
		}
	}
}

// ReponerConTurno es Reponer con el mismo turno.
func (s *Service) ReponerConTurno(ctx context.Context) error {
	_, err := cluster.TryRunExclusive(ctx, s.pool, cluster.KeyReviewAccount, func(ctx context.Context) error {
		_, err := s.Reponer(ctx)
		return err
	})
	return err
}

// Aplicar deja la cuenta como dice la configuracion. Repetirlo no cambia nada.
// Se corre al arrancar, antes de atender a nadie.
func (s *Service) Aplicar(ctx context.Context) error {
	encendida, porque := s.cfg.encendida()
	if !encendida {
		if porque != "" {
			s.log.Error("la cuenta de revision de las tiendas queda APAGADA", "motivo", porque)
		}
		return s.apagar(ctx)
	}
	if err := s.encender(ctx); err != nil {
		if errors.Is(err, errOtraCuenta) {
			// No es un fallo pasajero: reintentar no lo arregla.
			s.log.Error("la cuenta de revision de las tiendas queda APAGADA", "motivo", err.Error())
			return s.apagar(ctx)
		}
		return err
	}
	return nil
}

// estado es lo que hay que saber de la cuenta para decidir.
type estado struct {
	existe           bool
	status           string
	motivoDeBloqueo  string
	usuario          string
	hashDeContrasena string
	libroCerrado     bool
}

func (s *Service) leer(ctx context.Context) (estado, error) {
	e := estado{existe: true}
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(status, 'active'), COALESCE(blocked_reason, ''), COALESCE(username, ''), password_hash,
		       `+sqlLibroCerrado+`
		  FROM users WHERE id = $1 AND cuenta_revision`, CuentaID,
	).Scan(&e.status, &e.motivoDeBloqueo, &e.usuario, &e.hashDeContrasena, &e.libroCerrado)
	if errors.Is(err, pgx.ErrNoRows) {
		return estado{}, nil
	}
	if err != nil {
		return estado{}, fmt.Errorf("leer la cuenta de revision: %w", err)
	}
	return e, nil
}

// apagar cierra la entrada y despues el libro (libro.go). El orden importa: con
// la entrada cerrada ya nadie mueve nada, y lo retenido solo se puede devolver
// mientras las cuentas reciben.
func (s *Service) apagar(ctx context.Context) error {
	e, err := s.leer(ctx)
	if err != nil || !e.existe {
		return err
	}
	if e.status != "blocked" {
		if _, _, err := s.o.Sesiones.BlockUserAndRevokeSessions(ctx, CuentaID, motivoApagada, ""); err != nil {
			return fmt.Errorf("apagar la cuenta de revision: %w", err)
		}
		s.auditar("review_account_disabled")
	}
	// La marca se pone tambien cuando ya estaba bloqueada: un reinicio de Redis
	// pudo llevarsela.
	if err := s.o.Sesiones.MarkUserBlocked(ctx, CuentaID); err != nil {
		s.log.Warn("cuenta de revision apagada sin marca de bloqueo", "error", err.Error())
	}
	// Un acuerdo que venciera con las cuentas cerradas no se podria liquidar: el
	// barrido de escrow lo intentaria cada minuto y anotaria el fallo cada vez.
	if err := s.cerrarAcuerdos(ctx); err != nil {
		// Con el libro ya cerrado no se arregla reintentando: se recupera al
		// encender. Cualquier otro fallo si, y el barrido vuelve a intentarlo.
		if !errors.Is(err, ledger.ErrCuentaCerrada) {
			return err
		}
		s.log.Warn("cuenta de revision apagada con dinero de prueba retenido en acuerdos", "error", err.Error())
	}
	if err := s.cerrarLibro(ctx); err != nil {
		return err
	}
	// En cada arranque, no solo la primera vez: es lo que hay que ver en el
	// registro antes de volver a una version anterior.
	s.log.Info("cuenta de revision de las tiendas apagada")
	return nil
}

func (s *Service) encender(ctx context.Context) error {
	e, err := s.leer(ctx)
	if err != nil {
		return err
	}
	if !e.existe {
		if err := s.crear(ctx); err != nil {
			return traducirChoque(err)
		}
		s.auditar("review_account_enabled")
		s.log.Info("cuenta de revision de las tiendas creada")
	} else {
		if e.usuario != s.cfg.Usuario {
			if _, err := s.pool.Exec(ctx,
				`UPDATE users SET username = $2, updated_at = NOW() WHERE id = $1`, CuentaID, s.cfg.Usuario,
			); err != nil {
				return traducirChoque(err)
			}
		}
		if ok, err := hash.VerifyPin(s.cfg.Contrasena, e.hashDeContrasena); err != nil || !ok {
			nuevo, err := hash.HashPin(s.cfg.Contrasena)
			if err != nil {
				return fmt.Errorf("cifrar la contrasena: %w", err)
			}
			if err := s.o.Sesiones.ChangePasswordAndRevokeSessions(ctx, CuentaID, nuevo); err != nil {
				return fmt.Errorf("cambiar la contrasena de la cuenta de revision: %w", err)
			}
			s.auditar("review_account_password_set")
		}
		if e.status == "blocked" {
			if e.motivoDeBloqueo != motivoApagada {
				// El libro sigue la configuracion y no el bloqueo del panel: el dia
				// que lo quiten, la cuenta tiene que servir.
				if err := s.abrirLibro(ctx); err != nil {
					return err
				}
				s.log.Warn("la cuenta de revision esta bloqueada desde el panel y sigue asi: las tiendas no pueden entrar",
					"motivo", e.motivoDeBloqueo)
				return nil
			}
			// Primero la marca y despues la base, como cualquier desbloqueo (ver
			// auth/blocking.go).
			if err := s.o.Sesiones.ClearUserBlocked(ctx, CuentaID); err != nil {
				return fmt.Errorf("quitar la marca de bloqueo: %w", err)
			}
			if _, err := s.o.Sesiones.UnblockUser(ctx, CuentaID); err != nil {
				return fmt.Errorf("encender la cuenta de revision: %w", err)
			}
			s.auditar("review_account_enabled")
			s.log.Info("cuenta de revision de las tiendas encendida")
		}
		if e.status == "blocked" || e.libroCerrado {
			// Si se apago con una eliminacion en curso, sin el bloqueo vuelve a
			// estarlo. Se cancela aqui: el que la pidio ya no esta. Mirar tambien el
			// libro cubre el intento que se corto justo despues de desbloquearla.
			if _, err := s.o.Eliminacion.Reactivar(ctx, CuentaID); err != nil {
				return fmt.Errorf("reactivar la cuenta de revision: %w", err)
			}
		}
		// Antes de emitir: a una cuenta cerrada no le entra dinero.
		if err := s.abrirLibro(ctx); err != nil {
			return err
		}
	}
	if err := s.guardarContacto(ctx); err != nil {
		return err
	}
	return s.emitir(ctx)
}

// traducirChoque reconoce el nombre de usuario repetido.
func traducirChoque(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_users_username" {
		return errOtraCuenta
	}
	return err
}

// emitir pone en la cuenta el dinero de prueba que falte para llegar al
// objetivo. Mira lo ya EMITIDO y no el saldo: lo que quien revisa gasto sigue en
// el circuito y vuelve con Reponer. Si se mirara el saldo, cada revision sumaria
// dinero nuevo hasta pasar el monto que pide segundo factor.
func (s *Service) emitir(ctx context.Context) error {
	for _, o := range objetivos {
		emisora := ledger.ReviewFor(o.moneda)
		var emitido int64
		if err := s.pool.QueryRow(ctx, `
			SELECT COALESCE(SUM(CASE je.direction WHEN 'debit' THEN je.amount_minor ELSE -je.amount_minor END), 0)::bigint
			  FROM journal_entries je JOIN ledger_accounts la ON la.id = je.account_id
			 WHERE la.code = $1`, string(emisora),
		).Scan(&emitido); err != nil {
			return fmt.Errorf("leer lo emitido: %w", err)
		}
		falta := o.monto - emitido
		if falta <= 0 {
			continue
		}
		moneda := o.moneda
		if _, err := s.o.Libro.Post(ctx, &ledger.Posting{
			Description: "test balance for app review",
			// La llave lleva el objetivo: dos arranques a la vez no emiten dos veces.
			IdempotencyKey:    fmt.Sprintf("revision:emision:%s:%d", moneda, o.monto),
			TxID:              uuid.NewString(),
			CreatedBy:         CuentaID,
			EmisionDeRevision: true,
			// Sin reserva ni capital: nadie tiene que poner efectivo por un dinero
			// que no puede salir. Quien compara la reserva con lo que se debe suma
			// tambien SYSTEM:REVIEW, que esta en negativo, y asi no lo cuenta.
			Entries: []ledger.Entry{
				{Account: ledger.Account{SystemCode: emisora}, Side: ledger.Debit, AmountMinor: falta, Currency: moneda},
				{Account: ledger.Account{UserID: CuentaID}, Side: ledger.Credit, AmountMinor: falta, Currency: moneda},
			},
			EnLaMismaTx: func(ctx context.Context, tx pgx.Tx) error {
				return s.anotar(ctx, tx, transaction.TypeDeposit, falta, moneda, "Test balance for app review")
			},
		}); err != nil {
			return fmt.Errorf("emitir el dinero de prueba en %s: %w", moneda, err)
		}
	}
	return nil
}

func (s *Service) anotar(ctx context.Context, tx pgx.Tx, tipo string, monto int64, moneda, texto string) error {
	return s.o.Historial.RecordHistoryEnTx(ctx, tx, CuentaID, "", &transaction.CreateTransactionRequest{
		Type: tipo, Amount: monto, Currency: moneda, Description: texto,
	})
}

func (s *Service) auditar(accion string) {
	if s.o.AuditLogger == nil {
		return
	}
	s.o.AuditLogger.Log(audit.Event{
		UserID: CuentaID, Action: accion, ResourceType: "user", ResourceID: CuentaID, RiskLevel: "medium",
	})
}
