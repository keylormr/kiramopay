package transaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kiramopay/backend/internal/audit"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/wallet"
)

// MFAEnforcer (optional) gates high-value transactions. If non-nil and
// IsMFARequired returns true, the service expects a prior verified challenge
// for the user before the transaction proceeds.
type MFAEnforcer interface {
	IsMFARequired(amountMinor int64, currency string) bool
	HasVerifiedMFA(ctx context.Context, userID, purpose string) (bool, error)
}

// UIFReporter (optional) is notified, best-effort, after an outgoing
// transaction posts, so it can evaluate AML/UIF reporting thresholds. It must
// not block or fail the transaction.
//
// ReportEntrada es lo mismo para lo que ENTRA a la billetera (los tipos de
// TiposDeEntrada). Las transacciones multiples se acumulan "en efectivo o por
// cualquier otro medio de pago" (SUGEF 13-19 art. 20), no solo las salidas.
type UIFReporter interface {
	Report(ctx context.Context, userID, txID, currency string, amountMinor int64)
	ReportEntrada(ctx context.Context, userID, txID, currency string, amountMinor int64)
}

// RiskAssessor (optional) evalua una salida de dinero ANTES de moverla y
// devuelve la accion: "allow", "review" o "block".
//
// El motor de riesgo existia y no lo llamaba ningun servicio de dinero: solo
// era alcanzable por POST /fraud/assess, que es el propio usuario preguntando
// por su transaccion. Mientras tanto, la restriccion que pone el administrador
// no restringia nada.
//
// Corre FUERA de la transaccion del asiento a proposito: escribe filas propias
// (evaluacion, alerta, perfil) y un reintento del asiento las duplicaria. Es una
// reja de politica, no una garantia de saldo — para eso estan el tope y el libro.
type RiskAssessor interface {
	EvaluarSalida(ctx context.Context, userID, txType, txID string, amountMinor int64, currency string) (string, error)
}

// AccionBloquear es la respuesta del motor de riesgo que frena la salida.
const AccionBloquear = "block"

type Service struct {
	repo        *Repository
	walletRepo  *wallet.Repository
	ledger      *ledger.Engine
	auditLogger *audit.Logger
	mfa         MFAEnforcer
	uif         UIFReporter
	riesgo      RiskAssessor
	logger      *slog.Logger
}

// Options carries optional collaborators.
type Options struct {
	AuditLogger *audit.Logger
	MFA         MFAEnforcer
	UIF         UIFReporter
	// Risk puede ser nil: sin el, la salida no pasa por el motor de riesgo.
	Risk   RiskAssessor
	Logger *slog.Logger
}

func NewService(repo *Repository, walletRepo *wallet.Repository, l *ledger.Engine, opts *Options) *Service {
	if opts == nil {
		opts = &Options{}
	}
	return &Service{
		repo:        repo,
		walletRepo:  walletRepo,
		ledger:      l,
		auditLogger: opts.AuditLogger,
		mfa:         opts.MFA,
		uif:         opts.UIF,
		riesgo:      opts.Risk,
		logger:      opts.Logger,
	}
}

// ErrBloqueadoPorRiesgo: el motor de riesgo freno la salida. El texto llega al
// cliente, asi que se mantiene estable.
var ErrBloqueadoPorRiesgo = errors.New("this transaction was blocked by the risk engine")

// evaluarRiesgo corre la reja de riesgo sobre una salida de dinero.
//
// Un error del motor no frena el pago por si solo: EvaluarSalida ya devuelve
// "block" cuando lo que fallo es la lectura de la restriccion administrativa
// —que es la mitad que no puede quedar sin efecto— y "allow" cuando lo que fallo
// es el puntaje, que es una heuristica. Aqui solo se registra y se obedece.
func (s *Service) evaluarRiesgo(ctx context.Context, userID, txType, txID, currency string, amountMinor int64) error {
	if s.riesgo == nil {
		return nil
	}
	accion, err := s.riesgo.EvaluarSalida(ctx, userID, txType, txID, amountMinor, currency)
	if err != nil && s.logger != nil {
		s.logger.Warn("motor de riesgo", "error", err.Error(), "accion", accion, "user", userID)
	}
	if accion == AccionBloquear {
		return ErrBloqueadoPorRiesgo
	}
	return nil
}

// topesEnLaMismaTx devuelve el gancho que suma lo gastado y DECIDE dentro de la
// transaccion del asiento.
//
// checkDailyLimit sumaba con un SELECT suelto y decidia fuera de la transaccion
// que despues consumia esa decision: dos salidas simultaneas leian la misma suma
// y las dos pasaban, asi que el tope valia el doble. La comprobacion de mas
// arriba se conserva como cortesia —rechaza rapido sin abrir un asiento—, pero
// la que de verdad frena es esta.
//
// Corre ANTES de marcar la fila como completada: si corriera despues, la suma
// incluiria el propio movimiento y se contaria dos veces.
func (s *Service) topesEnLaMismaTx(userID, currency string, amountMinor int64, w *wallet.WalletRecord) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		diario, conocida := topeDiarioDe(w, currency)
		if !conocida {
			return fmt.Errorf("%w: %s", ErrMonedaSinTope, currency)
		}
		if diario > 0 {
			gastadoHoy, err := s.repo.DailyOutgoingMinorTx(ctx, tx, userID, currency)
			if err != nil {
				return fmt.Errorf("daily spend check: %w", err)
			}
			if gastadoHoy+amountMinor > diario {
				return ErrDailyLimitExceeded
			}
		}

		mensual, conocida := topeMensualDe(w, currency)
		if !conocida {
			return fmt.Errorf("%w: %s", ErrMonedaSinTope, currency)
		}
		if mensual > 0 {
			gastadoMes, err := s.repo.MonthlyOutgoingMinorTx(ctx, tx, userID, currency)
			if err != nil {
				return fmt.Errorf("monthly spend check: %w", err)
			}
			if gastadoMes+amountMinor > mensual {
				return ErrMonthlyLimitExceeded
			}
		}
		return nil
	}
}

// completarEnLaMismaTx devuelve el gancho que marca COMPLETADAS las filas de
// `transactions` DENTRO de la transaccion que escribe el asiento.
//
// Es la regla de la que dependen las demas: una fila esta 'completed' si y solo
// si su asiento confirmo. Antes el UPDATE corria despues de Post, por fuera, y
// de las dos formas se perdia plata:
//
//   - con el error descartado (`_ =` en CreateTransfer), una caida entre el
//     asiento y el UPDATE dejaba la fila en 'pending' para siempre con el
//     dinero ya movido: no aparece en la lista, no cuenta para el tope y la
//     conciliacion la marca como sobrante;
//   - con el error devuelto (CreateTransaction), se le contestaba "fallo" al
//     llamante DESPUES de que el asiento confirmo. Cripto lo leia como "el
//     debito no ocurrio" y no acreditaba el activo: al usuario le salia el
//     dinero de la billetera y no le entraba nada a cambio.
//
// Ver ledger.Posting.EnLaMismaTx. Un reintento por conflicto ejecuta esto otra
// vez sobre una transaccion nueva; el UPDATE es idempotente, asi que no importa.
func (s *Service) completarEnLaMismaTx(ids ...string) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		for _, id := range ids {
			if id == "" {
				continue
			}
			if err := s.repo.UpdateStatusTx(ctx, tx, id, StatusCompleted); err != nil {
				return fmt.Errorf("marcar completada %s: %w", id, err)
			}
		}
		return nil
	}
}

// marcarFallidaSinAsiento rotula la fila cuando el asiento NO confirmo.
//
// El error se descarta a proposito, y aqui si es correcto: no se movio dinero,
// asi que el rotulo es lo unico en juego. Si tambien se pierde, la fila queda
// en 'pending' y el proximo intento con la misma llave la reintenta igual, que
// es lo que hace la relectura de idempotencia de mas arriba.
func (s *Service) marcarFallidaSinAsiento(ctx context.Context, ids ...string) {
	for _, id := range ids {
		if id != "" {
			_ = s.repo.MarcarFallida(ctx, id)
		}
	}
}

// soloDeHoy decide si la fila sin completar y sin asiento que dejo un intento
// anterior se reusa. Si es de otro dia no: completarla le dejaria su fecha
// vieja al dinero que se mueve hoy, y el tope diario suma por created_date, asi
// que ese dinero no contaria para el tope de hoy. Queda fallida —no movio
// nada, el libro acaba de confirmar que la llave no tiene asiento— y el
// movimiento va en una fila de hoy, que la llave unica por dia admite.
// Devuelve la fila a reusar, o nil.
func (s *Service) soloDeHoy(ctx context.Context, rec *TransactionRecord) *TransactionRecord {
	if rec == nil || !deOtroDia(rec) {
		return rec
	}
	s.marcarFallidaSinAsiento(ctx, rec.ID)
	return nil
}

// hermanaQueGano: la llave tiene asiento, pero de OTRA fila de esta misma
// persona bajo esta misma llave. Es la carrera que abre soloDeHoy: el intento
// de otro dia seguia en vuelo —esperando el candado de la billetera,
// reintentando un conflicto— cuando este abrio su fila, y gano el asiento. El
// dinero se movio una vez; si esa fila describe el mismo movimiento (lo
// compara quien llama, como en la relectura), esto es su repeticion y no un
// error. Al reves tambien: si gano este, el otro la encuentra aqui. Devuelve
// nil si el asiento no es de una fila de esta persona con esta llave.
func (s *Service) hermanaQueGano(ctx context.Context, userID, llave, propia string) *TransactionRecord {
	hermana, err := s.repo.FindByIdempotencyKey(ctx, userID, llave)
	if err != nil || hermana == nil || hermana.ID == propia || hermana.Status != StatusCompleted {
		return nil
	}
	txID, existe, err := s.ledger.PostingTxID(ctx, llave)
	if err != nil || !existe || txID != hermana.ID {
		return nil
	}
	return hermana
}

// ErrLlaveDeOtroMovimiento: la llave de idempotencia ya tiene un asiento
// escrito, pero de OTRO movimiento. No se puede dar por hecho el actual.
var ErrLlaveDeOtroMovimiento = errors.New("idempotency key already belongs to another movement")

// ErrLlaveReutilizada: se pidio reintentar bajo una llave que existe, pero
// describiendo un movimiento distinto (otro monto, otra moneda u otro tipo).
var ErrLlaveReutilizada = errors.New("idempotency key reused for a different movement")

// completarAsientoRepetido cierra el caso en que el libro responde
// ErrIdempotent: ya hay un asiento con esta llave, o sea que el dinero se movio
// en un intento anterior. El gancho que marca la fila corrio en AQUELLA
// transaccion, no en esta, asi que aqui solo queda ponerla al dia.
//
// Antes comprueba que el asiento existente sea el de estas filas. Sin esa
// comprobacion, marcar 'completed' seria afirmar un movimiento de dinero que
// esta llamada no hizo y no puede ver.
func (s *Service) completarAsientoRepetido(ctx context.Context, llave, esperado string, ids ...string) error {
	hecho, err := s.repararFilaConAsiento(ctx, llave, esperado, ids...)
	if err != nil {
		return err
	}
	// Sin asiento no hay nada que dar por hecho: el libro dijo repetido y ya no
	// esta. Es un estado que no deberia ocurrir, y callarlo seria inventar.
	if !hecho {
		return fmt.Errorf("%w: %s", ErrLlaveDeOtroMovimiento, llave)
	}
	return nil
}

// repararFilaConAsiento cierra el caso de la fila que quedo SIN MARCAR aunque su
// asiento si confirmo — la herencia de cuando el UPDATE corria por fuera.
//
// Se comprueba ANTES de volver a evaluar saldo, tope y segundo factor, y esa
// posicion es parte del arreglo: ese dinero ya se movio, asi que volver a
// pedirle un segundo factor —que ya se consumio— o compararlo contra el tope
// del dia dejaria la fila rota para siempre y le diria al llamante que su pago
// no paso. En el retiro del saldo de un negocio es todavia mas claro: el saldo
// ya salio, asi que la comprobacion de fondos diria "insuficiente" sobre un
// retiro que ya ocurrio.
//
// Devuelve hecho=false cuando no hay asiento: ahi si es un movimiento por hacer.
func (s *Service) repararFilaConAsiento(ctx context.Context, llave, esperado string, ids ...string) (bool, error) {
	if llave == "" {
		return false, nil
	}
	txID, existe, err := s.ledger.PostingTxID(ctx, llave)
	if err != nil {
		return false, fmt.Errorf("leer asiento previo: %w", err)
	}
	if !existe {
		return false, nil
	}
	if txID != "" && txID != esperado {
		// El asiento es de otra fila: las de esta llamada no movieron nada.
		// Sin marcarlas quedaban 'pending' para siempre, y en una
		// transferencia lo recibido aparecia pendiente en el historial de
		// otra persona. Una que ya completo no se toca (ver MarcarFallida).
		s.marcarFallidaSinAsiento(ctx, ids...)
		return false, fmt.Errorf("%w: %s", ErrLlaveDeOtroMovimiento, llave)
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := s.repo.UpdateStatus(ctx, id, StatusCompleted); err != nil {
			return false, fmt.Errorf("marcar completada %s: %w", id, err)
		}
	}
	return true, nil
}

// mismoMovimiento comprueba que una fila que ya existe bajo la llave describa
// la MISMA operacion que se esta pidiendo. Una llave repetida con otro monto no
// es un reintento: es otra operacion pidiendo prestada una llave usada, y
// seguirla escribiria un asiento por un importe que la fila no dice.
//
// La contraparte tambien cuenta. En cripto es el activo: la misma llave y el
// mismo monto en colones para comprar otro activo es otra compra. El nombre se
// compara recortado como lo guarda la fila; sin eso, el reintento identico de
// un movimiento con un nombre largo pasaria por otro. Y la descripcion, cuando
// el pedido dice que la llave la cubre (ver LlaveCubreLaDescripcion).
func mismoMovimiento(previa *TransactionRecord, req *CreateTransactionRequest) bool {
	return previa.Amount == req.Amount &&
		previa.Currency == req.Currency &&
		previa.Type == req.Type &&
		previa.CounterpartyType == req.CounterpartyType &&
		previa.CounterpartyName == truncateCounterpartyName(req.CounterpartyName) &&
		(!req.LlaveCubreLaDescripcion || mismaDescripcion(previa, req.Description))
}

// mismaDescripcion compara con la descripcion que CreateTx guardo en metadata.
// Una metadata ilegible o sin descripcion no coincide con ninguna: no hay como
// saber que describia.
func mismaDescripcion(fila *TransactionRecord, descripcion string) bool {
	var m struct {
		Description *string `json:"description"`
	}
	if err := json.Unmarshal([]byte(fila.Metadata), &m); err != nil || m.Description == nil {
		return false
	}
	return *m.Description == descripcion
}

// mismaContraparte compara a quien iba la plata. Las filas escritas antes de
// guardarlo no lo dicen: con ellas se compara lo de siempre, y el reintento
// sigue siendo reintento.
func mismaContraparte(previa *TransactionRecord, id string) bool {
	return previa.contraparteID == "" || previa.contraparteID == idContraparte(id)
}

// destinoDe es a quien va la plata de una transferencia: la persona o el
// comercio.
func destinoDe(req *CreateTransferRequest) string {
	if req.ToMerchantID != "" {
		return req.ToMerchantID
	}
	return req.ToUserID
}

// mismaTransferencia es mismoMovimiento para la fila de quien envia: monto,
// moneda, tipo y a quien va. El nombre no se compara: es el que quien envia
// tiene guardado para su contacto, y cambiarlo entre el intento y su reintento
// no hace otra transferencia.
func mismaTransferencia(previa *TransactionRecord, req *CreateTransferRequest) bool {
	return previa.Amount == req.Amount &&
		previa.Currency == req.Currency &&
		previa.Type == req.TxType &&
		mismaContraparte(previa, destinoDe(req))
}

// mismaRecepcion es lo mismo para la fila de quien recibe: de quien viene.
func mismaRecepcion(previa *TransactionRecord, req *CreateTransferRequest) bool {
	return previa.Amount == req.Amount &&
		previa.Currency == req.Currency &&
		previa.Type == req.ReceiveType &&
		mismaContraparte(previa, req.FromUserID)
}

// mismoRetiro, para el retiro del saldo del negocio: monto, moneda y de que
// comercio sale. El nombre del comercio tampoco: puede cambiar entre el intento
// y su reintento sin que el retiro sea otro.
func mismoRetiro(previa *TransactionRecord, merchantID, currency string, amount int64) bool {
	return previa.Amount == amount &&
		previa.Currency == currency &&
		previa.Type == TypeMerchantWithdrawal &&
		mismaContraparte(previa, merchantID)
}

// normalizarMoneda pone la moneda por defecto. La relectura de idempotencia
// compara la moneda contra la de la fila que ya existe, asi que quien vaya a
// predecir esa comparacion tiene que normalizar igual: sin esto, un pedido sin
// moneda no coincidiria con su propia fila.
func normalizarMoneda(req *CreateTransactionRequest) {
	if req.Currency == "" {
		req.Currency = "CRC"
	}
}

// LlaveYaTieneRespuesta dice si CreateTransaction va a contestar ese pedido por
// la llave sola, sin que el saldo tenga nada que decir: porque la llave ya
// tiene el MISMO movimiento COMPLETADO —y entonces devuelve aquel— o porque la
// fila que ya existe describe OTRO movimiento —y entonces devuelve
// ErrLlaveReutilizada—.
//
// La necesita un modulo que, antes de llamar a CreateTransaction, hace una
// comprobacion de cortesia sobre un saldo que el propio movimiento consume.
// Esa comprobacion solo puede hablar cuando la respuesta depende de verdad del
// saldo: sobre la repeticion de algo que ya se cobro diria "no alcanza" sobre
// dinero que ya se movio, y sobre una llave prestada por otra operacion taparia
// el motivo real con uno que no se arregla teniendo mas saldo.
//
// La fila se busca solo por (persona, llave), sin mirar el tipo, igual que la
// relectura de CreateTransaction; lo que distingue una repeticion de una llave
// prestada es mismoMovimiento, que si compara el tipo. Por eso se compara aqui
// tambien, y no basta con "existe y esta completada": una llave completada bajo
// OTRA operacion no es la repeticion de esta.
//
// Una fila que existe, describe el MISMO movimiento y NO completo no cuenta,
// por la misma razon que en CreateTransaction: su asiento no confirmo, el
// dinero sigue donde estaba y ese pedido se va a reintentar de verdad sobre esa
// misma fila. Ahi la comprobacion de cortesia sigue diciendo la verdad.
//
// ORDEN: se pregunta DESPUES de leer el saldo, nunca antes. Son dos lecturas
// sueltas contra la base, y el pedido original que sigue en vuelo puede
// commitear entre una y otra; el orden es lo unico que impide que las dos caigan
// a cada lado de ese commit. El descuento y el rotulo 'completed' confirman en
// la MISMA transaccion, asi que un saldo que ya vio el descuento va seguido de
// una llave que ve 'completed' por fuerza. Al reves no: la llave se leeria
// 'todavia no completada' y, un instante despues, el saldo ya descontado.
func (s *Service) LlaveYaTieneRespuesta(ctx context.Context, userID string, req *CreateTransactionRequest) (bool, error) {
	if req.IdempotencyKey == "" {
		return false, nil
	}
	normalizarMoneda(req)
	fila, err := s.repo.FindByIdempotencyKey(ctx, userID, req.IdempotencyKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("leer la llave de idempotencia: %w", err)
	}
	if !mismoMovimiento(fila, req) {
		return true, nil
	}
	return fila.Status == StatusCompleted, nil
}

// TransferenciaYaTieneRespuesta es LlaveYaTieneRespuesta para CreateTransfer:
// dice si la transferencia va a contestar por la llave sola —porque ya tiene
// ESTA transferencia completada, o porque la llave es de otra—, sin que el
// saldo ni el cupo tengan nada que decir. Rigen las mismas reglas, incluida la
// del orden: se pregunta DESPUES de leer lo que la comprobacion de cortesia
// compara, nunca antes.
func (s *Service) TransferenciaYaTieneRespuesta(ctx context.Context, req *CreateTransferRequest) (bool, error) {
	if req.IdempotencyKey == "" {
		return false, nil
	}
	if req.Currency == "" {
		req.Currency = "CRC"
	}
	fila, err := s.repo.FindByIdempotencyKey(ctx, req.FromUserID, req.IdempotencyKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("leer la llave de idempotencia: %w", err)
	}
	if !mismaTransferencia(fila, req) {
		return true, nil
	}
	return fila.Status == StatusCompleted, nil
}

// TransferenciaHecha trae la transferencia COMPLETADA que quien envia ya hizo
// bajo esa llave, si es del mismo monto, moneda y tipo y fue al mismo
// telefono; nil si no la hay.
//
// La usa quien ya no puede resolver el destino. En SINPE, el reintento de un
// envio que ya salio busca otra vez a quien recibe por el telefono, y si esa
// cuenta se cerro entre el envio y el reintento no lo encuentra: contestaba
// "no es usuario" por un envio que si salio, y la pantalla lo daba por
// fallido. Por eso compara el telefono que el envio dejo en su fila, y no la
// cuenta de quien recibio, que ya no esta. Sin comparar el destino, la llave
// de un envio hecho contestaba por un pedido del mismo monto a OTRO numero:
// decia que aquel envio ya estaba hecho, con el nombre de quien lo recibio.
// Sin telefono no hay destino que comparar, y no contesta nada: las filas que
// no lo guardaron (las de antes de guardarlo) tampoco. Contestarlo no mueve
// nada.
func (s *Service) TransferenciaHecha(ctx context.Context, fromUserID, llave string, monto int64, moneda, tipo, telefono string) (*TransactionRecord, error) {
	if llave == "" || telefono == "" {
		return nil, nil
	}
	fila, err := s.repo.FindByIdempotencyKey(ctx, fromUserID, llave)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("leer la llave de idempotencia: %w", err)
	}
	if fila.Status != StatusCompleted || fila.Amount != monto || fila.Currency != moneda || fila.Type != tipo ||
		fila.CounterpartyPhone != telefono {
		return nil, nil
	}
	return fila, nil
}

// CreateTransaction is the public entry point used by HTTP handlers for
// simple user-initiated transactions. Internal callers (sinpe, qr, splitpay)
// should prefer CreateTransfer which expresses BOTH legs of a transfer.
func (s *Service) CreateTransaction(ctx context.Context, userID string, req *CreateTransactionRequest) (*TransactionRecord, error) {
	rec, _, err := s.CrearOReconocer(ctx, userID, req)
	return rec, err
}

// CrearOReconocer es CreateTransaction con un dato mas: repetido dice si la
// respuesta es la de un movimiento que ya estaba hecho bajo esa llave, es decir,
// si esta llamada NO movio dinero. Lo necesita quien le muestra el resultado a
// una persona: la repeticion que llega despues de un corte de red no es una
// operacion nueva, y celebrarla como nueva le hace creer que paso dos veces.
//
// Repeticion es todo lo que contesta otra llamada: la fila que ya estaba
// completada, la que estaba sin marcar aunque su asiento confirmo, la insercion
// que gano un intento simultaneo y ya completo, y el asiento que otro intento ya
// escribio. La fila 'failed' o 'pending' sin asiento no lo es: ahi el dinero se
// mueve en esta llamada, por primera vez.
func (s *Service) CrearOReconocer(ctx context.Context, userID string, req *CreateTransactionRequest) (*TransactionRecord, bool, error) {
	// La moneda y el monto se normalizan ANTES de la relectura de idempotencia
	// porque esa relectura compara la fila existente contra estos campos: sin
	// normalizar, un pedido sin moneda no coincidiria con su propia fila.
	normalizarMoneda(req)
	if req.Amount <= 0 {
		return nil, false, fmt.Errorf("amount must be positive")
	}

	// Un tipo ENTRANTE acredita desde una cuenta de sistema, asi que solo puede
	// originarlo otro servicio del backend. Sin esta puerta, cualquier tipo que
	// no estuviera en isOutgoing caia por descarte en la rama de credito y
	// acreditaba dinero real saltandose saldo, limite diario y MFA, que viven
	// todos dentro del `if` de abajo.
	if !isOutgoing(req.Type) && !req.Internal {
		return nil, false, ErrCreditNotAllowed
	}

	// Relectura de idempotencia, antes de tocar nada mas. Solo un movimiento
	// COMPLETADO es una repeticion; una fila 'failed' o 'pending' significa que
	// el asiento NO confirmo, y devolverla como exito —que es lo que se hacia—
	// le decia al llamante que su plata se movio cuando no se movio, y dejaba
	// el reintento sin ocurrir jamas. Lo que se hace con esa fila es
	// reintentarla SOBRE ELLA MISMA: la llave del libro es la que decide si el
	// dinero se mueve o no, no esta lectura.
	var previa *TransactionRecord
	if req.IdempotencyKey != "" {
		existing, err := s.repo.FindByIdempotencyKey(ctx, userID, req.IdempotencyKey)
		if err == nil && existing != nil {
			// La comprobacion va ANTES de dar la repeticion por buena: devolver
			// el movimiento viejo ante un monto nuevo es lo que hacia que
			// cripto acreditara activo por una cifra que el libro no debito.
			if !mismoMovimiento(existing, req) {
				return nil, false, fmt.Errorf("%w: %s", ErrLlaveReutilizada, req.IdempotencyKey)
			}
			if existing.Status == StatusCompleted {
				return existing, true, nil
			}
			hecho, err := s.repararFilaConAsiento(ctx, req.IdempotencyKey, existing.ID, existing.ID)
			if err != nil {
				return nil, false, err
			}
			if hecho {
				existing.Status = StatusCompleted
				return existing, true, nil
			}
			previa = s.soloDeHoy(ctx, existing)
		}
	}

	w, err := s.walletRepo.FindByUserID(ctx, userID)
	if err != nil {
		return nil, false, fmt.Errorf("wallet not found")
	}

	if isOutgoing(req.Type) {
		totalCost := req.Amount + req.Fee
		if req.Currency == "CRC" && w.BalanceCRC < totalCost {
			return nil, false, ErrSaldoInsuficiente
		}
		if req.Currency == "USD" && w.BalanceUSD < totalCost {
			return nil, false, ErrSaldoInsuficiente
		}
		if err := s.checkDailyLimit(ctx, userID, req.Currency, req.Amount, w); err != nil {
			return nil, false, err
		}

		if s.mfa != nil && s.mfa.IsMFARequired(req.Amount, req.Currency) {
			ok, err := s.mfa.HasVerifiedMFA(ctx, userID, "high_value_tx")
			if err != nil {
				return nil, false, fmt.Errorf("mfa check: %w", err)
			}
			if !ok {
				return nil, false, ErrMFARequired
			}
		}

		// La reja de riesgo va ANTES de escribir la fila: una salida bloqueada
		// no deja rastro de un movimiento que nunca se intento mover.
		if err := s.evaluarRiesgo(ctx, userID, req.Type, req.IdempotencyKey, req.Currency, req.Amount); err != nil {
			return nil, false, err
		}
	}

	// Insert tx in pending with idempotency_key persisted. Un reintento sobre
	// una fila que ya existe la reusa: insertar otra chocaria con la llave, y
	// abandonar dejaria el movimiento sin hacerse para siempre.
	tx := previa
	if tx == nil {
		creada, err := s.repo.Create(ctx, userID, w.ID, req)
		if err != nil {
			// Un intento simultaneo con la misma llave gano la insercion. Si su
			// fila describe este mismo movimiento, se sigue sobre ella: la llave
			// del asiento es la que decide cual de los dos mueve el dinero.
			if !errors.Is(err, ErrDuplicate) || creada == nil {
				return nil, false, fmt.Errorf("create transaction: %w", err)
			}
			// Si describe OTRO, es otra operacion con una llave prestada, y la
			// regla es la de la relectura de arriba. Seguir sobre esa fila
			// asentaria el monto de este pedido con el id de una fila que dice
			// otro: el libro moveria uno y el tope y la UIF contarian el otro.
			// Y si esa fila ya completo, devolverla seria contestar "ya estaba
			// hecho" por una operacion que nunca se hizo.
			if !mismoMovimiento(creada, req) {
				return nil, false, fmt.Errorf("%w: %s", ErrLlaveReutilizada, req.IdempotencyKey)
			}
			if creada.Status == StatusCompleted {
				return creada, true, nil
			}
		}
		tx = creada
	}

	// Build the ledger posting for outgoing/incoming legs against the reserve
	// (or, for crypto, the external position plus the own-capital swap) for
	// now; callers that know the peer should use CreateTransfer instead.
	posting := s.buildSingleSidedPosting(tx, req)
	completar := s.completarEnLaMismaTx(tx.ID)
	var topes func(context.Context, pgx.Tx) error
	if isOutgoing(req.Type) {
		// El tope suma y decide DENTRO del asiento. La comprobacion de mas
		// arriba se queda como cortesia: rechaza rapido y sin abrir un asiento,
		// pero la que frena bajo concurrencia es esta.
		topes = s.topesEnLaMismaTx(userID, req.Currency, req.Amount, w)
	}
	// El mismo orden que en CreateTransfer: el tope primero, para que quien se
	// pasa del limite reciba ESE motivo; despues lo del modulo; y el estado al
	// final, para que la suma del tope no cuente el propio movimiento.
	delModulo, idFila := req.EnLaMismaTx, tx.ID
	posting.EnLaMismaTx = func(ctx context.Context, dbtx pgx.Tx) error {
		if topes != nil {
			if err := topes(ctx, dbtx); err != nil {
				return err
			}
		}
		if delModulo != nil {
			if err := delModulo(ctx, dbtx, idFila); err != nil {
				return err
			}
		}
		return completar(ctx, dbtx)
	}
	var repetido bool
	if _, err := s.ledger.Post(ctx, posting); err != nil {
		if !errors.Is(err, ledger.ErrIdempotent) {
			s.marcarFallidaSinAsiento(ctx, tx.ID)
			return nil, false, fmt.Errorf("post ledger: %w", err)
		}
		if err := s.completarAsientoRepetido(ctx, req.IdempotencyKey, tx.ID, tx.ID); err != nil {
			if h := s.hermanaQueGano(ctx, userID, req.IdempotencyKey, tx.ID); h != nil && mismoMovimiento(h, req) {
				return h, true, nil
			}
			return nil, false, err
		}
		// El asiento lo escribio otro intento con esta misma llave: el dinero
		// se movio alla, no aqui.
		repetido = true
	}
	// El estado tambien se refleja en lo que se devuelve: la fila que arma el
	// repositorio nace 'pending' y el llamante —y el JSON que sale al cliente—
	// se quedaba con ese rotulo aunque el dinero ya se hubiera movido.
	tx.Status = StatusCompleted

	if isOutgoing(req.Type) {
		if s.auditLogger != nil {
			s.auditLogger.LogTransfer(userID, tx.ID, req.Amount, req.Currency, "")
		}
		if s.uif != nil {
			s.uif.Report(ctx, userID, tx.ID, req.Currency, req.Amount)
		}
	} else if s.uif != nil && EsEntrada(req.Type) {
		s.uif.ReportEntrada(ctx, userID, tx.ID, req.Currency, req.Amount)
	}
	return tx, repetido, nil
}

// CreateTransferRequest carries both legs of an internal transfer.
// MerchantBalance is the shop's own balance in minor units, derived from the
// journal (no cache, so it cannot drift).
func (s *Service) MerchantBalance(ctx context.Context, merchantID, currency string) (int64, error) {
	return s.ledger.MerchantBalance(ctx, merchantID, currency)
}

// MismoCircuito dice si una persona le puede mover dinero a otra: las dos del
// circuito de revision, o ninguna. Ver ledger.Engine.MismoCircuito.
func (s *Service) MismoCircuito(ctx context.Context, deQuien, aQuien string) error {
	if s == nil {
		return nil // sin motor de transferencias no hay dinero que separar
	}
	return s.ledger.MismoCircuito(ctx, ledger.Account{UserID: deQuien}, ledger.Account{UserID: aQuien})
}

// WithdrawMerchantToUser moves money from a shop's balance into the owner's
// personal wallet: debit the merchant account, credit the user wallet. The
// engine updates the user's balance cache from the credit leg.
//
// The caller supplies idempotencyKey so a retried or double-tapped withdrawal
// settles once. The replay lookup runs BEFORE any balance read: a retry of a
// withdrawal that already drained the balance must return the original result,
// not "insufficient". The balance pre-check here is a fast-fail courtesy only —
// the race-free enforcement is the ledger's in-tx negativity check.
//
// merchantName is the shop's display name for the history row; this service has
// no merchant repository, and the caller already loaded the merchant to check
// ownership. Empty is fine (the frontend falls back to a generic title) — it
// used to store the merchant UUID, which surfaced raw in the history.
//
// repetido dice si el retiro ya estaba hecho bajo esa llave y esta llamada no
// movio nada, con la misma regla que TransferirOReconocer: la pantalla lo
// necesita para no darle al dueño por nuevo un retiro que no hizo.
func (s *Service) WithdrawMerchantToUser(
	ctx context.Context, merchantID, merchantName, userID, currency string, amount int64, idempotencyKey string,
) (*TransactionRecord, bool, error) {
	if amount <= 0 {
		return nil, false, fmt.Errorf("amount must be positive")
	}
	w, err := s.walletRepo.FindByUserID(ctx, userID)
	if err != nil {
		return nil, false, fmt.Errorf("wallet not found")
	}
	if idempotencyKey == "" {
		idempotencyKey = "mwithdraw:" + uuid.New().String()
	}
	// Misma regla que en CreateTransaction: solo un retiro COMPLETADO es una
	// repeticion. Este era el tercer sitio del mismo defecto —el que la lista
	// de hallazgos no nombraba— y aqui pesa mas que en ningun otro: un retiro
	// que fallo devuelto como exito deja el saldo del negocio adentro y al
	// dueño convencido de que ya lo saco.
	var previa *TransactionRecord
	if existing, _ := s.repo.FindByIdempotencyKey(ctx, userID, idempotencyKey); existing != nil {
		if !mismoRetiro(existing, merchantID, currency, amount) {
			return nil, false, fmt.Errorf("%w: %s", ErrLlaveReutilizada, idempotencyKey)
		}
		if existing.Status == StatusCompleted {
			return existing, true, nil
		}
		// La reparacion va antes de leer el saldo del negocio, y por la razon
		// que ya explicaba el comentario de arriba: un retiro que ya salio
		// dejaria el saldo corto y la comprobacion diria "insuficiente" sobre
		// algo que ya ocurrio.
		hecho, err := s.repararFilaConAsiento(ctx, idempotencyKey, existing.ID, existing.ID)
		if err != nil {
			return nil, false, err
		}
		if hecho {
			existing.Status = StatusCompleted
			return existing, true, nil
		}
		previa = s.soloDeHoy(ctx, existing)
	}
	bal, err := s.ledger.MerchantBalance(ctx, merchantID, currency)
	if err != nil {
		return nil, false, fmt.Errorf("read merchant balance: %w", err)
	}
	if bal < amount {
		return nil, false, ErrInsufficientMerchantBalance
	}

	rec := previa
	if rec == nil {
		creada, err := s.repo.Create(ctx, userID, w.ID, &CreateTransactionRequest{
			Type:             TypeMerchantWithdrawal,
			Amount:           amount,
			Currency:         currency,
			CounterpartyType: "merchant",
			CounterpartyName: merchantName,
			Description:      "Retiro del saldo del negocio",
			IdempotencyKey:   idempotencyKey,
			contraparteID:    merchantID,
		})
		if err != nil {
			// A concurrent retry won the insert; it owns the posting. Se sigue
			// sobre su fila en vez de devolverla: si ese intento se cayo antes
			// de postear, abandonar aqui dejaria el retiro sin hacerse.
			if !errors.Is(err, ErrDuplicate) || creada == nil {
				return nil, false, fmt.Errorf("create withdrawal tx: %w", err)
			}
			// Pero solo si es ESTE retiro. Con otro monto, seguir sobre esa
			// fila asentaria este monto con el id de una fila que dice otro; y
			// si ya completo, devolverla seria contestar "ya estaba hecho" por
			// un retiro que nunca se hizo.
			if !mismoRetiro(creada, merchantID, currency, amount) {
				return nil, false, fmt.Errorf("%w: %s", ErrLlaveReutilizada, idempotencyKey)
			}
			if creada.Status == StatusCompleted {
				return creada, true, nil
			}
		}
		rec = creada
	}

	var repetido bool
	_, err = s.ledger.Post(ctx, &ledger.Posting{
		Description:    fmt.Sprintf("merchant withdrawal %d %s", amount, currency),
		IdempotencyKey: idempotencyKey,
		TxID:           rec.ID,
		CreatedBy:      userID,
		Entries: []ledger.Entry{
			{Account: ledger.Account{MerchantID: merchantID}, Side: ledger.Debit, AmountMinor: amount, Currency: currency},
			{Account: ledger.Account{UserID: userID}, Side: ledger.Credit, AmountMinor: amount, Currency: currency},
		},
		Metadata:    map[string]any{"merchant_id": merchantID, "to_user": userID},
		EnLaMismaTx: s.completarEnLaMismaTx(rec.ID),
	})
	if err != nil {
		if !errors.Is(err, ledger.ErrIdempotent) {
			s.marcarFallidaSinAsiento(ctx, rec.ID)
			if errors.Is(err, ledger.ErrInsufficientFunds) {
				return nil, false, ErrInsufficientMerchantBalance
			}
			return nil, false, fmt.Errorf("post withdrawal: %w", err)
		}
		if err := s.completarAsientoRepetido(ctx, idempotencyKey, rec.ID, rec.ID); err != nil {
			if h := s.hermanaQueGano(ctx, userID, idempotencyKey, rec.ID); h != nil && mismoRetiro(h, merchantID, currency, amount) {
				return h, true, nil
			}
			return nil, false, err
		}
		// El asiento lo escribio otro intento con esta misma llave.
		repetido = true
	}
	rec.Status = StatusCompleted
	return rec, repetido, nil
}

type CreateTransferRequest struct {
	FromUserID string
	ToUserID   string
	// ToMerchantID credits a shop's own ledger balance instead of a user wallet
	// (business income is kept apart from the owner's personal money; they
	// withdraw explicitly). Mutually exclusive with ToUserID. When set there is
	// no receiver `transactions` row: the shop's record is the qr_payments row
	// plus the journal entry.
	ToMerchantID   string
	Amount         int64
	Currency       string
	Fee            int64
	Description    string
	IdempotencyKey string
	TxType         string // for the sender's transactions row
	ReceiveType    string // for the receiver's transactions row (e.g. p2p_receive)

	// SenderCounterpartyName is the display name of WHO RECEIVES, shown on the
	// sender's history row; ReceiverCounterpartyName is who sent, shown on the
	// receiver's row. Both optional — the frontend falls back to a generic
	// per-type title when empty, so callers pass what they know (SINPE knows the
	// contact, QR knows the shop) and never fail a transfer over a name.
	SenderCounterpartyName   string
	ReceiverCounterpartyName string

	// SenderCounterpartyPhone es el telefono de quien recibe, en la fila de
	// quien envia. Lo pasa SINPE: cuando la cuenta de quien recibio ya no
	// existe, es lo que distingue el reintento de aquel envio de un pedido del
	// mismo monto a otro numero (ver TransferenciaHecha).
	SenderCounterpartyPhone string

	// EnLaMismaTx, si viene, corre DENTRO de la transaccion que escribe el
	// asiento, junto con el cambio de estado de las dos filas: si devuelve
	// error, el dinero no se mueve. Recibe el id de la fila del EMISOR, que es
	// a lo que cuelga el asiento: un modulo que escribe su propia fila —la
	// venta del QR, el movimiento del escrow— necesita apuntar a ella.
	//
	// Existe para el modulo que necesita reclamar algo en exclusiva al cobrar
	// —el codigo QR de un solo uso, que hoy se comprueba antes y se marca
	// despues, y por eso dos personas pueden pagarlo a la vez—. Rigen las
	// mismas reglas que ledger.Posting.EnLaMismaTx: escribir solo por el `tx`
	// que se recibe, y ningun efecto irreversible adentro.
	EnLaMismaTx func(ctx context.Context, tx pgx.Tx, txID string) error

	// FeeFromReceiver selects who absorbs Fee. Default (false) is the historical
	// payer-absorbed model: the payer pays Amount + Fee, the receiver is credited
	// the full Amount, and Fee is booked to SYSTEM:FEES. When true (merchant
	// model), the payer pays exactly Amount, the receiver is credited
	// Amount - Fee, and Fee is booked to SYSTEM:FEES. Either way the posting is
	// balanced and Fee always lands in SYSTEM:FEES.
	FeeFromReceiver bool
}

// CompletarTransferenciaAsentada pone al dia las filas de una transferencia
// cuyo asiento ya confirmo, para el modulo que reconoce el reintento por su
// cuenta y no vuelve a pedirla: un pago QR a un comercio que cerro, o a un
// codigo que se retiro, despues de cobrar. El reintento normal pasa por
// TransferirOReconocer, que ya las repara; este no, y sin esto la fila que una
// caida dejo 'pending' entre el asiento y la marca quedaba asi para siempre.
//
// No mueve dinero: sin asiento no marca nada, y una fila que describe otro
// movimiento no se toca.
func (s *Service) CompletarTransferenciaAsentada(ctx context.Context, req *CreateTransferRequest) error {
	if req.IdempotencyKey == "" {
		return nil
	}
	previa, _ := s.repo.FindByIdempotencyKey(ctx, req.FromUserID, req.IdempotencyKey)
	if previa == nil || !mismaTransferencia(previa, req) {
		return nil
	}
	ids := []string{previa.ID}
	completas := previa.Status == StatusCompleted
	if req.ToMerchantID == "" {
		if recv := s.recepcionDe(ctx, req); recv != nil {
			ids = append(ids, recv.ID)
			completas = completas && recv.Status == StatusCompleted
		}
	}
	if completas {
		return nil
	}
	_, err := s.repararFilaConAsiento(ctx, req.IdempotencyKey, previa.ID, ids...)
	return err
}

// recepcionDe trae la fila de quien recibe que cuelga de la llave. Una fila
// que describe otro movimiento —la llave choco con la de otra persona— no es
// de esta transferencia: no se devuelve, no se repara ni se reusa.
func (s *Service) recepcionDe(ctx context.Context, req *CreateTransferRequest) *TransactionRecord {
	recv, _ := s.repo.FindByIdempotencyKey(ctx, req.ToUserID, pairKey(req.IdempotencyKey, "recv"))
	if recv != nil && !mismaRecepcion(recv, req) {
		return nil
	}
	return recv
}

// CreateTransfer atomically debits sender, credits receiver, books fee to
// SYSTEM:FEES, and writes 2 transactions rows (one each). All in one tx.
func (s *Service) CreateTransfer(ctx context.Context, req *CreateTransferRequest) (sender, receiver *TransactionRecord, err error) {
	sender, receiver, _, err = s.TransferirOReconocer(ctx, req)
	return sender, receiver, err
}

// TransferirOReconocer es CreateTransfer con un dato mas: repetido dice si la
// respuesta es la de una transferencia que ya estaba hecha bajo esa llave, es
// decir, si esta llamada NO movio dinero. Lo necesita quien se lo muestra a una
// persona —la repeticion no es otro envio, y celebrarla como nuevo le hace
// creer que salio dos veces— y quien hace algo hacia afuera solo cuando la
// plata se mueve, como avisarle a quien recibe.
//
// Repeticion es lo mismo que en CrearOReconocer: la fila que ya estaba
// completada, la que estaba sin marcar aunque su asiento confirmo, la insercion
// que gano un intento simultaneo y ya completo, y el asiento que otro intento
// ya escribio. Las filas 'failed' o 'pending' sin asiento no lo son: ahi el
// dinero se mueve en esta llamada, por primera vez.
func (s *Service) TransferirOReconocer(ctx context.Context, req *CreateTransferRequest) (sender, receiver *TransactionRecord, repetido bool, err error) {
	if req.Amount <= 0 {
		return nil, nil, false, fmt.Errorf("amount must be positive")
	}
	toMerchant := req.ToMerchantID != ""
	if toMerchant && req.ToUserID != "" {
		return nil, nil, false, fmt.Errorf("only one of ToUserID/ToMerchantID allowed")
	}
	if !toMerchant && req.ToUserID == "" {
		return nil, nil, false, fmt.Errorf("receiver required")
	}
	if !toMerchant && req.FromUserID == req.ToUserID {
		return nil, nil, false, fmt.Errorf("sender and receiver must differ")
	}
	if req.Fee < 0 {
		return nil, nil, false, fmt.Errorf("fee must not be negative")
	}
	// In the merchant model the fee is carved out of the amount, so it must leave
	// a positive credit for the receiver (the ledger rejects non-positive entries).
	if req.FeeFromReceiver && req.Fee >= req.Amount {
		return nil, nil, false, fmt.Errorf("fee must be less than amount")
	}
	if req.Currency == "" {
		req.Currency = "CRC"
	}

	// Idempotency: if already done, return BOTH existing rows. The receiver leg
	// was stored under the derived "recv" key, so look it up too — callers that
	// record a follow-on row keyed off the receiver can then detect the replay.
	//
	// Y solo un movimiento COMPLETADO es una repeticion: devolver una fila
	// 'failed' como exito le decia al que cobra que ya le pagaron. Una fila que
	// no completo significa que el asiento no confirmo, asi que se reintenta
	// sobre esas mismas filas.
	var previaEmisor, previaReceptor *TransactionRecord
	if req.IdempotencyKey != "" {
		if existing, _ := s.repo.FindByIdempotencyKey(ctx, req.FromUserID, req.IdempotencyKey); existing != nil {
			// La misma llave con otro monto, hacia otra persona o a otro
			// comercio no es el reintento de aquella transferencia: devolverla
			// le diria a quien envia que la plata llego a donde nunca la mando.
			if !mismaTransferencia(existing, req) {
				return nil, nil, false, fmt.Errorf("%w: %s", ErrLlaveReutilizada, req.IdempotencyKey)
			}
			// A merchant collection has no receiver row to replay.
			var recv *TransactionRecord
			if !toMerchant {
				recv = s.recepcionDe(ctx, req)
			}
			if existing.Status == StatusCompleted {
				return existing, recv, true, nil
			}
			var idRecv string
			if recv != nil {
				idRecv = recv.ID
			}
			hecho, err := s.repararFilaConAsiento(ctx, req.IdempotencyKey, existing.ID, existing.ID, idRecv)
			if err != nil {
				return nil, nil, false, err
			}
			if hecho {
				existing.Status = StatusCompleted
				if recv != nil {
					recv.Status = StatusCompleted
				}
				return existing, recv, true, nil
			}
			// Cada fila por su lado: la de quien envia y la de quien recibe
			// se crean juntas, pero un intento que cruzo la medianoche puede
			// haberlas dejado en dias distintos.
			previaEmisor, previaReceptor = s.soloDeHoy(ctx, existing), s.soloDeHoy(ctx, recv)
		}
	}

	senderWallet, err := s.walletRepo.FindByUserID(ctx, req.FromUserID)
	if err != nil {
		return nil, nil, false, fmt.Errorf("sender wallet not found")
	}
	var receiverWallet *wallet.WalletRecord
	if !toMerchant {
		receiverWallet, err = s.walletRepo.FindByUserID(ctx, req.ToUserID)
		if err != nil {
			return nil, nil, false, fmt.Errorf("receiver wallet not found")
		}
	}

	// El dinero de prueba de la cuenta de revision no sale de su circuito, ni
	// entra el de nadie mas. Lo decide el asiento; aqui se rechaza antes de
	// dejarle a la otra persona una fila fallida en su historial.
	if err := s.ledger.MismoCircuito(ctx, ledger.Account{UserID: req.FromUserID},
		ledger.Account{UserID: req.ToUserID, MerchantID: req.ToMerchantID}); err != nil {
		return nil, nil, false, err
	}

	// The payer only funds the fee when it is payer-absorbed; in the merchant
	// model the fee comes out of the receiver's credit, so the payer needs Amount.
	senderTotal := req.Amount
	if !req.FeeFromReceiver {
		senderTotal += req.Fee
	}
	if req.Currency == "CRC" && senderWallet.BalanceCRC < senderTotal {
		return nil, nil, false, ErrSaldoInsuficiente
	}
	if req.Currency == "USD" && senderWallet.BalanceUSD < senderTotal {
		return nil, nil, false, ErrSaldoInsuficiente
	}
	if err := s.checkDailyLimit(ctx, req.FromUserID, req.Currency, req.Amount, senderWallet); err != nil {
		return nil, nil, false, err
	}

	if s.mfa != nil && s.mfa.IsMFARequired(req.Amount, req.Currency) {
		ok, err := s.mfa.HasVerifiedMFA(ctx, req.FromUserID, "high_value_tx")
		if err != nil {
			return nil, nil, false, fmt.Errorf("mfa check: %w", err)
		}
		if !ok {
			return nil, nil, false, ErrMFARequired
		}
	}

	// La reja de riesgo, antes de escribir las filas.
	if err := s.evaluarRiesgo(ctx, req.FromUserID, req.TxType, req.IdempotencyKey, req.Currency, req.Amount); err != nil {
		return nil, nil, false, err
	}

	// The fee shows on whichever party absorbs it: the payer's row in the classic
	// model, the receiver's row (a deduction from what they collect) in the
	// merchant model.
	senderFee, receiverFee := req.Fee, int64(0)
	if req.FeeFromReceiver {
		senderFee, receiverFee = 0, req.Fee
	}
	senderReq := &CreateTransactionRequest{
		Type:              req.TxType,
		Amount:            req.Amount,
		Currency:          req.Currency,
		Fee:               senderFee,
		CounterpartyType:  "user",
		CounterpartyName:  req.SenderCounterpartyName,
		CounterpartyPhone: req.SenderCounterpartyPhone,
		Description:       req.Description,
		IdempotencyKey:    req.IdempotencyKey,
		contraparteID:     destinoDe(req),
	}
	receiveReq := &CreateTransactionRequest{
		Type:             req.ReceiveType,
		Amount:           req.Amount,
		Currency:         req.Currency,
		Fee:              receiverFee,
		CounterpartyType: "user",
		CounterpartyName: req.ReceiverCounterpartyName,
		Description:      req.Description,
		// Receiver idempotency: derive deterministically to avoid double-credit.
		IdempotencyKey: pairKey(req.IdempotencyKey, "recv"),
		contraparteID:  req.FromUserID,
	}

	sender = previaEmisor
	if sender == nil {
		sender, err = s.repo.Create(ctx, req.FromUserID, senderWallet.ID, senderReq)
		if err != nil && !errors.Is(err, ErrDuplicate) {
			return nil, nil, false, fmt.Errorf("create sender tx: %w", err)
		}
		// Un intento simultaneo con la misma llave gano la insercion. Se sigue
		// sobre su fila solo si es ESTA transferencia: con otro monto se
		// asentaria este monto con el id de una fila que dice otro, y con otro
		// destino se le dejaria a otra persona un recibido sin plata.
		if errors.Is(err, ErrDuplicate) && sender != nil {
			if !mismaTransferencia(sender, req) {
				return nil, nil, false, fmt.Errorf("%w: %s", ErrLlaveReutilizada, req.IdempotencyKey)
			}
			// Y si ya completo, es la repeticion de esta transferencia, igual
			// que en la relectura de arriba.
			if sender.Status == StatusCompleted {
				var recv *TransactionRecord
				if !toMerchant {
					recv = s.recepcionDe(ctx, req)
				}
				return sender, recv, true, nil
			}
		}
	}
	// Sin fila del emisor no hay a que colgar el asiento: `sender.ID` es el
	// TxID del posteo. Puede venir nil cuando la insercion choco por llave
	// duplicada y la relectura de esa fila tambien fallo.
	if sender == nil {
		return nil, nil, false, fmt.Errorf("create sender tx: fila no disponible")
	}
	// A shop is not a user: its side of the collection is the qr_payments row
	// plus the journal entry, so there is no receiver `transactions` row.
	if !toMerchant {
		receiver = previaReceptor
		if receiver == nil {
			receiver, err = s.repo.Create(ctx, req.ToUserID, receiverWallet.ID, receiveReq)
			if err != nil && !errors.Is(err, ErrDuplicate) {
				return nil, nil, false, fmt.Errorf("create receiver tx: %w", err)
			}
			// La fila de quien recibe ya es de otro movimiento: la llave choco
			// con la de otra persona. Esta transferencia no se puede asentar
			// sobre ella, y la fila propia de quien envia se cierra como
			// fallida para que no quede 'pending' para siempre.
			if errors.Is(err, ErrDuplicate) && receiver != nil && !mismaRecepcion(receiver, req) {
				s.marcarFallidaSinAsiento(ctx, sender.ID)
				return nil, nil, false, fmt.Errorf("%w: %s", ErrLlaveReutilizada, req.IdempotencyKey)
			}
		}
		if receiver == nil {
			return nil, nil, false, fmt.Errorf("create receiver tx: fila no disponible")
		}
	}

	// Build the balanced posting. Two fee models, both booking Fee to SYSTEM:FEES:
	//   payer-absorbed (default): payer -Amount-Fee, receiver +Amount, fees +Fee.
	//   merchant-absorbed (FeeFromReceiver): payer -Amount, receiver +Amount-Fee, fees +Fee.
	feeAccount := ledger.SystemFeesCRC
	if req.Currency == "USD" {
		feeAccount = ledger.SystemFeesUSD
	}
	// The credit leg lands either in a user wallet or in the shop's own account.
	creditAccount := ledger.Account{UserID: req.ToUserID}
	if toMerchant {
		creditAccount = ledger.Account{MerchantID: req.ToMerchantID}
	}
	var entries []ledger.Entry
	if req.Fee > 0 && req.FeeFromReceiver {
		entries = []ledger.Entry{
			{Account: ledger.Account{UserID: req.FromUserID}, Side: ledger.Debit, AmountMinor: req.Amount, Currency: req.Currency},
			{Account: creditAccount, Side: ledger.Credit, AmountMinor: req.Amount - req.Fee, Currency: req.Currency},
			{Account: ledger.Account{SystemCode: feeAccount}, Side: ledger.Credit, AmountMinor: req.Fee, Currency: req.Currency},
		}
	} else {
		entries = []ledger.Entry{
			{Account: ledger.Account{UserID: req.FromUserID}, Side: ledger.Debit, AmountMinor: req.Amount, Currency: req.Currency},
			{Account: creditAccount, Side: ledger.Credit, AmountMinor: req.Amount, Currency: req.Currency},
		}
		if req.Fee > 0 {
			entries = append(entries,
				ledger.Entry{Account: ledger.Account{UserID: req.FromUserID}, Side: ledger.Debit, AmountMinor: req.Fee, Currency: req.Currency},
				ledger.Entry{Account: ledger.Account{SystemCode: feeAccount}, Side: ledger.Credit, AmountMinor: req.Fee, Currency: req.Currency},
			)
		}
	}

	// La comision sale del pasivo (de quien paga) y ya no es de los usuarios:
	// la reserva la entrega al capital propio, para que siga igual a lo que se
	// les debe.
	if req.Fee > 0 {
		entries = append(entries, ledger.ReservaACapital(req.Currency, req.Fee)...)
	}

	p := &ledger.Posting{
		Description:    fmt.Sprintf("transfer %s %d %s", req.TxType, req.Amount, req.Currency),
		IdempotencyKey: req.IdempotencyKey,
		TxID:           sender.ID,
		CreatedBy:      req.FromUserID,
		Entries:        entries,
		Metadata: map[string]any{
			"from_user":   req.FromUserID,
			"to_user":     req.ToUserID,
			"to_merchant": req.ToMerchantID,
			"description": req.Description,
		},
	}
	// A merchant collection has no receiver row (`receiver` is nil): the shop's
	// record is qr_payments + the journal entry.
	var idReceptor string
	if receiver != nil {
		idReceptor = receiver.ID
	}
	// El orden adentro del gancho: primero el tope, despues lo que reclama el
	// llamante, y al final el cambio de estado.
	//
	// El tope va primero para que quien se pasa del limite reciba ESE motivo y
	// no el del modulo. Y el estado va al final porque la suma del tope no puede
	// incluir el movimiento que se esta haciendo: contaria dos veces.
	completar := s.completarEnLaMismaTx(sender.ID, idReceptor)
	topes := s.topesEnLaMismaTx(req.FromUserID, req.Currency, req.Amount, senderWallet)
	p.EnLaMismaTx = func(ctx context.Context, tx pgx.Tx) error {
		if err := topes(ctx, tx); err != nil {
			return err
		}
		if req.EnLaMismaTx != nil {
			if err := req.EnLaMismaTx(ctx, tx, sender.ID); err != nil {
				return err
			}
		}
		return completar(ctx, tx)
	}
	if _, err := s.ledger.Post(ctx, p); err != nil {
		if !errors.Is(err, ledger.ErrIdempotent) {
			s.marcarFallidaSinAsiento(ctx, sender.ID, idReceptor)
			return nil, nil, false, fmt.Errorf("post ledger: %w", err)
		}
		if err := s.completarAsientoRepetido(ctx, req.IdempotencyKey, sender.ID, sender.ID, idReceptor); err != nil {
			if h := s.hermanaQueGano(ctx, req.FromUserID, req.IdempotencyKey, sender.ID); h != nil && mismaTransferencia(h, req) {
				var recv *TransactionRecord
				if !toMerchant {
					recv = s.recepcionDe(ctx, req)
				}
				return h, recv, true, nil
			}
			return nil, nil, false, err
		}
		// El asiento lo escribio otro intento con esta misma llave: el dinero
		// se movio alla, no aqui. Lo dice el libro, y no si el gancho del
		// llamante corrio: el gancho pudo correr en una pasada que despues se
		// deshizo.
		repetido = true
	}
	sender.Status = StatusCompleted
	if receiver != nil {
		receiver.Status = StatusCompleted
	}

	if s.auditLogger != nil {
		s.auditLogger.LogTransfer(req.FromUserID, sender.ID, req.Amount, req.Currency, "")
	}
	if s.uif != nil {
		s.uif.Report(ctx, req.FromUserID, sender.ID, req.Currency, req.Amount)
		// Lo que sale de uno entra al otro. El cobro de un comercio no tiene
		// fila de quien recibe: el comercio lleva su cuenta en el libro.
		if receiver != nil {
			s.uif.ReportEntrada(ctx, req.ToUserID, receiver.ID, req.Currency, req.Amount)
		}
	}
	return sender, receiver, repetido, nil
}

// ErrSaldoInsuficiente: la billetera no alcanza para la salida. El texto es el
// mismo que ya salia al cliente cuando era un fmt.Errorf suelto; el sentinela
// existe para que un handler lo reconozca sin comparar cadenas.
var ErrSaldoInsuficiente = errors.New("insufficient balance")

// ErrCreditNotAllowed indica que se pidio un tipo entrante desde fuera del
// backend. Acreditar dinero lo decide el servicio que sabe de donde viene.
var ErrCreditNotAllowed = errors.New("this transaction type cannot be requested by a client")

// ErrMFARequired indicates the user must verify MFA before this tx proceeds.
var ErrMFARequired = errors.New("mfa challenge required")

// ErrDailyLimitExceeded: la salida del dia superaria el tope de la billetera,
// que depende del nivel de KYC (kyc.LevelLimits). El texto es exactamente el
// que ya salia al cliente antes de existir el sentinela, para no cambiarle el
// mensaje a nadie.
var ErrDailyLimitExceeded = errors.New("daily spending limit exceeded")

// ErrMonthlyLimitExceeded: la salida del mes superaria el tope mensual de la
// billetera. Ese tope existia en la base, lo calculaba KYC por nivel y el perfil
// se lo mostraba a la persona como una promesa — y no lo comparaba nadie. Se
// podia gastar el tope diario todos los dias del mes sin tocarlo.
var ErrMonthlyLimitExceeded = errors.New("monthly spending limit exceeded")

// ErrMonedaSinTope: se intento sacar dinero en una moneda para la que no hay
// tope diario definido. Dejarla pasar "sin tope" seria el mismo agujero que el
// tope por moneda vino a cerrar, con otro nombre.
var ErrMonedaSinTope = errors.New("no daily limit defined for this currency")

// ErrInsufficientMerchantBalance rejects a withdrawal larger than the shop's
// journal-derived balance. The exact string reaches the client as the 400
// message, so keep it stable.
var ErrInsufficientMerchantBalance = errors.New("insufficient business balance")

// RecordHistory inserts a COMPLETED history row for a movement whose money
// already moved through the ledger elsewhere (e.g. escrow fund/release/refund
// post directly against SYSTEM:ESCROW). It performs no balance checks and no
// posting — it only makes the movement visible in the user's transaction
// list. Idempotent via the request's IdempotencyKey (duplicates are ignored).
func (s *Service) RecordHistory(ctx context.Context, userID string, req *CreateTransactionRequest) error {
	w, err := s.walletRepo.FindByUserID(ctx, userID)
	if err != nil {
		return fmt.Errorf("find wallet: %w", err)
	}
	// La fila y su estado se escriben en una sola transaccion. Eran dos
	// escrituras sueltas: si la segunda se perdia, quedaba en la lista del
	// usuario un movimiento 'pending' de un dinero que ya se habia movido y que
	// nadie iba a completar nunca, porque el reintento choca con la llave.
	dbtx, err := s.repo.Pool().Begin(ctx)
	if err != nil {
		return fmt.Errorf("record history: %w", err)
	}
	defer dbtx.Rollback(ctx) //nolint:errcheck

	if err := s.RecordHistoryEnTx(ctx, dbtx, userID, w.ID, req); err != nil {
		return err
	}
	return dbtx.Commit(ctx)
}

// RecordHistoryEnTx escribe la fila de historial por una transaccion que abrio
// OTRO modulo — tipicamente la del asiento, via ledger.Posting.EnLaMismaTx.
//
// Existe porque un modulo que mueve dinero por su cuenta (escrow, payouts) tenia
// que elegir entre anotar el movimiento fuera de su transaccion —y quedarse sin
// fila si esa escritura se caia, con el dinero ya movido— o no anotarlo. Con
// esto, la fila del historial y el asiento se confirman juntos.
//
// walletID lo pasa quien llama porque normalmente ya cargo la billetera; si va
// vacio, se busca.
func (s *Service) RecordHistoryEnTx(
	ctx context.Context, tx pgx.Tx, userID, walletID string, req *CreateTransactionRequest,
) error {
	if walletID == "" {
		w, err := s.walletRepo.FindByUserID(ctx, userID)
		if err != nil {
			return fmt.Errorf("find wallet: %w", err)
		}
		walletID = w.ID
	}
	fila, err := s.repo.CreateTx(ctx, tx, userID, walletID, req)
	if err != nil {
		// Una llave repetida quiere decir que el movimiento ya quedo anotado.
		if errors.Is(err, ErrDuplicate) {
			return nil
		}
		return fmt.Errorf("record history: %w", err)
	}
	return s.repo.UpdateStatusTx(ctx, tx, fila.ID, StatusCompleted)
}

func (s *Service) GetTransaction(ctx context.Context, id string) (*TransactionRecord, error) {
	return s.repo.FindByID(ctx, id)
}

func (s *Service) ListTransactions(ctx context.Context, userID string, req *ListTransactionsRequest) (*TransactionListResponse, error) {
	return s.repo.ListByUser(ctx, userID, req)
}

// CheckLimits comprueba que sacar amountMinor no pase NI el tope diario NI el
// mensual de la billetera.
//
// La exponen escrow, marketplace y payouts, que mueven dinero fuera de la
// billetera por su propio camino. La regla vive AQUI y en ningun otro lado;
// duplicarla es como se llega a dos topes distintos.
//
// Se llamaba CheckDailyLimit y comprobaba solo el diario. El mensual existia en
// la base, lo calculaba KYC por nivel, se escribia al aprobar una verificacion y
// el perfil se lo mostraba a la persona — sin que nada lo comparara jamas. El
// nombre nuevo es parte del arreglo: el viejo describia lo que hacia y por eso
// no delataba lo que faltaba.
func (s *Service) CheckLimits(ctx context.Context, userID, currency string, amountMinor int64) error {
	w, err := s.walletRepo.FindByUserID(ctx, userID)
	if err != nil {
		return fmt.Errorf("wallet not found")
	}
	return s.checkDailyLimit(ctx, userID, currency, amountMinor, w)
}

// CheckLimitsEnTx es CheckLimits DENTRO de la transaccion del asiento. Es la que
// frena de verdad.
//
// CheckLimits por fuera suma lo gastado con un SELECT suelto y decide antes de
// la transaccion que despues lo consume: dos salidas simultaneas leen la misma
// suma y las dos pasan. Adentro del gancho, postOnce ya bloqueo la billetera
// del pagador (FOR UPDATE), asi que la segunda salida espera a que la primera
// confirme y su suma ya la incluye. Es la misma regla que usan las
// transferencias (topesEnLaMismaTx); se exporta para payouts y marketplace.
//
// Tiene que correr ANTES de escribir la fila del historial del propio
// movimiento: si no, la suma lo contaria dos veces.
func (s *Service) CheckLimitsEnTx(ctx context.Context, tx pgx.Tx, userID, currency string, amountMinor int64) error {
	w, err := s.walletRepo.FindByUserID(ctx, userID)
	if err != nil {
		return fmt.Errorf("wallet not found")
	}
	return s.topesEnLaMismaTx(userID, currency, amountMinor, w)(ctx, tx)
}

// CheckLimitsConBloqueoEnTx es CheckLimitsEnTx para quien mueve valor por una
// transaccion PROPIA, sin pasar por el libro — hoy, el envio de cripto entre
// personas, que mueve un activo de crypto_assets y ni toca la billetera.
//
// CheckLimitsEnTx no se basta sola ahi. Lo que hace que frene bajo concurrencia
// no es correr adentro de una transaccion: es que el libro ya bloqueo la
// billetera del pagador (postOnce, `SELECT ... FOR UPDATE`) antes de llamarla.
// Sin ese candado, dos salidas simultaneas leen la misma suma del dia y las dos
// pasan — el tope diario se puede duplicar con solo tocar el boton dos veces.
//
// Toma el MISMO candado y en el mismo lugar del orden —la billetera primero,
// despues lo que el modulo mueva— para que no pueda trabarse cruzado con un
// asiento del libro.
func (s *Service) CheckLimitsConBloqueoEnTx(ctx context.Context, tx pgx.Tx, userID, currency string, amountMinor int64) error {
	if _, err := tx.Exec(ctx,
		`SELECT 1 FROM wallets WHERE user_id = $1::uuid FOR UPDATE`, userID,
	); err != nil {
		return fmt.Errorf("lock wallet %s: %w", userID, err)
	}
	return s.CheckLimitsEnTx(ctx, tx, userID, currency, amountMinor)
}

// topeDiarioDe elige el tope de la MONEDA del movimiento.
//
// Antes se pasaba siempre w.DailyLimit, que esta en centimos de COLON, y se
// comparaba contra el monto viniera en la moneda que viniera. En dolares eso no
// frenaba nada: USD 5.000 son 500.000 centimos, muy por debajo de los
// 10.000.000 de un tope basico, asi que una billetera en dolares podia mover
// unas 26 veces su tope — por transferencia y por escrow por igual.
//
// Devuelve false para una moneda sin tope definido. No hay conversion a
// proposito: el tipo de cambio de la base esta congelado desde su semilla y
// derivar un tope de el seria heredar ese problema.
func topeDiarioDe(w *wallet.WalletRecord, currency string) (int64, bool) {
	switch strings.ToUpper(currency) {
	case "CRC":
		return w.DailyLimit, true
	case "USD":
		return w.DailyLimitUSD, true
	}
	return 0, false
}

// topeMensualDe: mismo criterio por moneda que topeDiarioDe, y por la misma
// razon. No hay conversion.
func topeMensualDe(w *wallet.WalletRecord, currency string) (int64, bool) {
	switch strings.ToUpper(currency) {
	case "CRC":
		return w.MonthlyLimit, true
	case "USD":
		return w.MonthlyLimitUSD, true
	}
	return 0, false
}

// checkDailyLimit es la version interna, para los llamantes que ya cargaron la
// billetera y no tienen por que volver a consultarla.
func (s *Service) checkDailyLimit(ctx context.Context, userID, currency string, amountMinor int64, w *wallet.WalletRecord) error {
	dailyLimit, conocida := topeDiarioDe(w, currency)
	if !conocida {
		// Una moneda para la que no hay tope definido no puede salir "sin
		// tope": seria exactamente el agujero que esto cierra, con otro nombre.
		return fmt.Errorf("%w: %s", ErrMonedaSinTope, currency)
	}
	if dailyLimit <= 0 {
		return nil // sin tope configurado
	}
	spentToday, err := s.repo.DailyOutgoingMinor(ctx, userID, currency)
	if err != nil {
		return fmt.Errorf("daily spend check: %w", err)
	}
	if spentToday+amountMinor > dailyLimit {
		return ErrDailyLimitExceeded
	}
	return s.checkMonthlyLimit(ctx, userID, currency, amountMinor, w)
}

// checkMonthlyLimit espeja al diario: mismo criterio de moneda, misma lista de
// tipos de salida, misma decision de negarse cuando la moneda no tiene tope.
func (s *Service) checkMonthlyLimit(ctx context.Context, userID, currency string, amountMinor int64, w *wallet.WalletRecord) error {
	monthlyLimit, conocida := topeMensualDe(w, currency)
	if !conocida {
		return fmt.Errorf("%w: %s", ErrMonedaSinTope, currency)
	}
	if monthlyLimit <= 0 {
		return nil // sin tope configurado
	}
	spentThisMonth, err := s.repo.MonthlyOutgoingMinor(ctx, userID, currency)
	if err != nil {
		return fmt.Errorf("monthly spend check: %w", err)
	}
	if spentThisMonth+amountMinor > monthlyLimit {
		return ErrMonthlyLimitExceeded
	}
	return nil
}

// buildSingleSidedPosting arma el asiento de un movimiento contra el exterior
// (recibos, recargas, compra y venta de cripto, y los depositos y retiros que
// llegan con Internal). La regla es la de las reservas: en cada moneda, la
// reserva queda EXACTAMENTE igual a lo que se les debe a los usuarios.
//
//   - Plata que cruza la frontera del sistema (recibo, recarga, retiro o
//     deposito): la contraparte es la RESERVA. El pasivo baja (o sube) y la
//     reserva baja (o sube) lo mismo. Antes la contraparte era SYSTEM:EXTERNAL,
//     que no es reserva: cada salida dejaba reserva de mas y cada entrada
//     dejaba reserva de menos.
//   - Cripto: la plata no sale del sistema, pasa a ser de KiramoPay. La
//     contraparte sigue siendo SYSTEM:EXTERNAL (la posicion de cripto con los
//     usuarios) y la reserva y el capital propio se pasan lo que cambio el
//     pasivo: comprar cripto baja el pasivo y la reserva entrega ese efectivo
//     al capital; vender lo sube y el capital lo pone en la reserva.
//   - Una comision (Fee) baja el pasivo pero ya no es de los usuarios: pasa de
//     la reserva al capital propio.
func (s *Service) buildSingleSidedPosting(tx *TransactionRecord, req *CreateTransactionRequest) *ledger.Posting {
	// Las cuentas se eligen por la moneda del movimiento. Anotar un asiento en
	// dolares contra una cuenta declarada en colones deja la contraparte con
	// dos monedas mezcladas y arruina cualquier conciliacion por moneda.
	external := ledger.SystemExternalCRC
	feeAccount := ledger.SystemFeesCRC
	if req.Currency == "USD" {
		external = ledger.SystemExternalUSD
		feeAccount = ledger.SystemFeesUSD
	}
	reserve := ledger.ReserveFor(req.Currency)

	user := ledger.Account{UserID: tx.UserID}
	entries := []ledger.Entry{}
	switch {
	case req.Type == TypeCryptoBuy:
		entries = append(entries,
			ledger.Entry{Account: user, Side: ledger.Debit, AmountMinor: req.Amount, Currency: req.Currency},
			ledger.Entry{Account: ledger.Account{SystemCode: external}, Side: ledger.Credit, AmountMinor: req.Amount, Currency: req.Currency},
		)
		entries = append(entries, ledger.ReservaACapital(req.Currency, req.Amount)...)
	case req.Type == TypeCryptoSell:
		entries = append(entries,
			ledger.Entry{Account: ledger.Account{SystemCode: external}, Side: ledger.Debit, AmountMinor: req.Amount, Currency: req.Currency},
			ledger.Entry{Account: user, Side: ledger.Credit, AmountMinor: req.Amount, Currency: req.Currency},
		)
		entries = append(entries, ledger.CapitalAReserva(req.Currency, req.Amount)...)
	case isOutgoing(req.Type):
		entries = append(entries,
			ledger.Entry{Account: user, Side: ledger.Debit, AmountMinor: req.Amount, Currency: req.Currency},
			ledger.Entry{Account: ledger.Account{SystemCode: reserve}, Side: ledger.Credit, AmountMinor: req.Amount, Currency: req.Currency},
		)
	default:
		entries = append(entries,
			ledger.Entry{Account: ledger.Account{SystemCode: reserve}, Side: ledger.Debit, AmountMinor: req.Amount, Currency: req.Currency},
			ledger.Entry{Account: user, Side: ledger.Credit, AmountMinor: req.Amount, Currency: req.Currency},
		)
	}
	if isOutgoing(req.Type) && req.Fee > 0 {
		entries = append(entries,
			ledger.Entry{Account: user, Side: ledger.Debit, AmountMinor: req.Fee, Currency: req.Currency},
			ledger.Entry{Account: ledger.Account{SystemCode: feeAccount}, Side: ledger.Credit, AmountMinor: req.Fee, Currency: req.Currency},
		)
		entries = append(entries, ledger.ReservaACapital(req.Currency, req.Fee)...)
	}

	return &ledger.Posting{
		Description:    req.Type,
		IdempotencyKey: req.IdempotencyKey,
		TxID:           tx.ID,
		CreatedBy:      tx.UserID,
		Entries:        entries,
	}
}

func pairKey(base, suffix string) string {
	if base == "" {
		return ""
	}
	return base + ":" + suffix
}

func isOutgoing(txType string) bool {
	switch txType {
	case TypeSinpeSend, TypeQRPayment, TypeBillPayment, TypeRecharge, TypeWithdrawal, TypeP2PSend, TypeCryptoBuy:
		return true
	default:
		return false
	}
}
