package splitpay

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/middleware"
	"github.com/kiramopay/backend/internal/transaction"
	"github.com/kiramopay/backend/pkg/response"
)

type Handler struct {
	service *Service
}

func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

func (h *Handler) CreateSplit(w http.ResponseWriter, r *http.Request) {
	userID := middleware.GetUserID(r.Context())
	var req CreateSplitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "INVALID_BODY", "invalid request body")
		return
	}

	group, shares, err := h.service.CreateSplit(r.Context(), userID, &req)
	if err != nil {
		writeCreateSplitError(w, err)
		return
	}

	response.JSON(w, http.StatusCreated, map[string]interface{}{
		"group":  group,
		"shares": shares,
	})
}

// writeCreateSplitError traduce un error de CreateSplit a un codigo estable.
//
// Antes los nueve rechazos de forma llegaban con el mismo codigo generico
// CREATE_FAILED y el texto crudo en ingles de fmt.Errorf, incluyendo montos en
// centimos ("the shares (40000) add up to more than the total (30000)") — la
// pantalla los mostraba tal cual dentro de una app en espanol (hallazgo QA
// n=52). Ahora cada caso tiene su propio codigo; el mensaje que viaja es fijo
// y solo para diagnostico, nunca lo que decide que ve la persona: eso lo elige
// la pantalla a partir del CODIGO, en su propio idioma y con sus propios
// montos (que ya tiene en colones, sin depender de este texto).
func writeCreateSplitError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrTitleRequired):
		response.Error(w, http.StatusBadRequest, "SPLIT_TITLE_REQUIRED", "title is required")
	case errors.Is(err, ErrInvalidAmount):
		response.Error(w, http.StatusBadRequest, "SPLIT_INVALID_AMOUNT", "total amount must be positive")
	case errors.Is(err, ErrParticipantRequired):
		response.Error(w, http.StatusBadRequest, "SPLIT_PARTICIPANT_REQUIRED", "at least one participant besides you is required")
	case errors.Is(err, ErrPhoneRequired):
		response.Error(w, http.StatusBadRequest, "SPLIT_PHONE_REQUIRED", "participant needs a phone number")
	case errors.Is(err, ErrInvalidPhone):
		response.Error(w, http.StatusBadRequest, "SPLIT_INVALID_PHONE", "participant phone is not a valid number")
	case errors.Is(err, ErrAccountNotFound):
		response.Error(w, http.StatusUnprocessableEntity, "SPLIT_ACCOUNT_NOT_FOUND", "participant has no KiramoPay account")
	case errors.Is(err, ledger.ErrCircuitoDeRevision):
		response.Error(w, http.StatusForbidden, "REVIEW_ACCOUNT_LIMITED", ledger.ErrCircuitoDeRevision.Error())
	case errors.Is(err, ErrSelfIncluded):
		response.Error(w, http.StatusBadRequest, "SPLIT_SELF_INCLUDED", "cannot include your own phone as a participant")
	case errors.Is(err, ErrDuplicateParticipant):
		response.Error(w, http.StatusBadRequest, "SPLIT_DUPLICATE_PARTICIPANT", "participant appears twice in the split")
	case errors.Is(err, ErrTotalTooSmall):
		response.Error(w, http.StatusBadRequest, "SPLIT_TOTAL_TOO_SMALL", "total is too small to split among the participants")
	case errors.Is(err, ErrCustomAmountRequired):
		response.Error(w, http.StatusBadRequest, "SPLIT_CUSTOM_AMOUNT_REQUIRED", "custom participant amount must be positive")
	case errors.Is(err, ErrExceedsTotal):
		response.Error(w, http.StatusBadRequest, "SPLIT_EXCEEDS_TOTAL", "custom shares add up to more than the total")
	case errors.Is(err, ErrPercentageRequired):
		response.Error(w, http.StatusBadRequest, "SPLIT_PERCENTAGE_REQUIRED", "participant percentage must be positive")
	case errors.Is(err, ErrPercentageExceedsTotal):
		response.Error(w, http.StatusBadRequest, "SPLIT_PERCENTAGE_EXCEEDS_TOTAL", "percentages add up to more than 100")
	case errors.Is(err, ErrPercentageRoundsToZero):
		response.Error(w, http.StatusBadRequest, "SPLIT_PERCENTAGE_ROUNDS_TO_ZERO", "percentage rounds down to zero")
	case errors.Is(err, ErrInvalidSplitType):
		response.Error(w, http.StatusBadRequest, "SPLIT_INVALID_TYPE", "invalid split type")
	case errors.Is(err, ErrInvalidRequest):
		response.Error(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid request")
	default:
		// ErrAccountLookupUnavailable y cualquier fallo de infraestructura
		// (escribir el grupo, la transaccion) caen aqui: son 500, y
		// response.Error ya blinda el mensaje que sale al cliente.
		response.Error(w, http.StatusInternalServerError, "CREATE_FAILED", err.Error())
	}
}

func (h *Handler) GetSplit(w http.ResponseWriter, r *http.Request) {
	userID := middleware.GetUserID(r.Context())
	if userID == "" {
		response.Error(w, http.StatusUnauthorized, "UNAUTHORIZED", "user not authenticated")
		return
	}
	groupID := chi.URLParam(r, "id")
	group, shares, err := h.service.GetSplit(r.Context(), groupID)
	if err != nil {
		response.Error(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	// Ownership check: only the creator or a participant may read the split (IDOR).
	allowed := group.CreatorID == userID
	for _, s := range shares {
		if s.UserID == userID {
			allowed = true
			break
		}
	}
	if !allowed {
		response.Error(w, http.StatusNotFound, "NOT_FOUND", "split not found")
		return
	}

	response.JSON(w, http.StatusOK, map[string]interface{}{
		"group":  group,
		"shares": shares,
	})
}

func (h *Handler) ListSplits(w http.ResponseWriter, r *http.Request) {
	userID := middleware.GetUserID(r.Context())
	groups, err := h.service.ListUserSplits(r.Context(), userID)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "FETCH_FAILED", err.Error())
		return
	}
	response.JSON(w, http.StatusOK, groups)
}

func (h *Handler) PayShare(w http.ResponseWriter, r *http.Request) {
	userID := middleware.GetUserID(r.Context())
	groupID := chi.URLParam(r, "id")

	if err := h.service.PayShare(r.Context(), userID, groupID); err != nil {
		status, code, msg := respuestaDelPago(err)
		response.Error(w, status, code, msg)
		return
	}
	response.NoContent(w)
}

// motivosDelModulo son los rechazos propios de la division: salen con su texto
// fijo, sin el prefijo del modulo ni el rastro de las capas por las que subio.
var motivosDelModulo = []struct {
	err error
	msg string
}{
	{ErrGroupNotFound, "split not found"},
	{ErrNotActive, "split is no longer active"},
	{ErrNoShareForUser, "no share for this user in the split"},
	{ErrCuotaNoReclamable, "the share is no longer pending"},
	{ErrUnauthenticated, "user not authenticated"},
}

// respuestaDelPago traduce el rechazo del pago de una cuota.
//
// Los motivos del dinero salen con el MISMO codigo que en el resto de las
// salidas (SINPE, recibos, pagos), para que la pantalla los explique igual. El
// texto que viaja es el del motivo y no err.Error(): el error sube envuelto en
// prefijos internos ("settle split share: ...") y un 4xx sale tal cual. Lo que
// no se reconoce es un 500: nada que corregir en el pedido, y response.Error
// deja el detalle en el log y no lo manda al cliente.
func respuestaDelPago(err error) (int, string, string) {
	switch {
	// Quien creo el reparto pidio eliminar su cuenta: el libro rechazo limpio y
	// nada se movio. Sin el texto interno, que le diria a un tercero que esa
	// cuenta esta cerrada.
	case errors.Is(err, ledger.ErrCuentaCerrada):
		return http.StatusUnprocessableEntity, "RECIPIENT_UNAVAILABLE",
			"the recipient account cannot receive money"
	case errors.Is(err, ledger.ErrCircuitoDeRevision):
		return http.StatusForbidden, "REVIEW_ACCOUNT_LIMITED", ledger.ErrCircuitoDeRevision.Error()
	// El segundo factor: desde 100.000 colones el pago pide un desafio
	// verificado. Se verifica y se reintenta la misma peticion.
	case errors.Is(err, transaction.ErrMFARequired):
		return http.StatusPreconditionRequired, "MFA_REQUIRED",
			"verified MFA challenge required for this amount"
	case errors.Is(err, transaction.ErrSaldoInsuficiente),
		errors.Is(err, ledger.ErrInsufficientFunds):
		return http.StatusUnprocessableEntity, "INSUFFICIENT_BALANCE",
			transaction.ErrSaldoInsuficiente.Error()
	case errors.Is(err, transaction.ErrDailyLimitExceeded):
		return http.StatusUnprocessableEntity, "DAILY_LIMIT_EXCEEDED",
			transaction.ErrDailyLimitExceeded.Error()
	case errors.Is(err, transaction.ErrMonthlyLimitExceeded):
		return http.StatusUnprocessableEntity, "MONTHLY_LIMIT_EXCEEDED",
			transaction.ErrMonthlyLimitExceeded.Error()
	case errors.Is(err, transaction.ErrBloqueadoPorRiesgo):
		return http.StatusBadRequest, "TRANSFER_BLOCKED", transaction.ErrBloqueadoPorRiesgo.Error()
	}
	for _, m := range motivosDelModulo {
		if errors.Is(err, m.err) {
			return http.StatusBadRequest, "PAY_FAILED", m.msg
		}
	}
	return http.StatusInternalServerError, "PAY_FAILED", err.Error()
}

func (h *Handler) DeclineShare(w http.ResponseWriter, r *http.Request) {
	userID := middleware.GetUserID(r.Context())
	groupID := chi.URLParam(r, "id")

	if err := h.service.DeclineShare(r.Context(), userID, groupID); err != nil {
		response.Error(w, http.StatusBadRequest, "DECLINE_FAILED", err.Error())
		return
	}
	response.NoContent(w)
}

func (h *Handler) CancelSplit(w http.ResponseWriter, r *http.Request) {
	userID := middleware.GetUserID(r.Context())
	groupID := chi.URLParam(r, "id")

	if err := h.service.CancelSplit(r.Context(), userID, groupID); err != nil {
		status, code, msg := respuestaDeLaCancelacion(err)
		response.Error(w, status, code, msg)
		return
	}
	response.NoContent(w)
}

// respuestaDeLaCancelacion traduce el rechazo de cancelar una division.
//
// Una division donde alguien ya pago sale con su propio codigo y un 409: la
// peticion es valida, es el estado de la division lo que la impide, y la pantalla
// lo explica en el idioma de la persona a partir del CODIGO. Los demas motivos del
// modulo conservan CANCEL_FAILED. Lo que no se reconoce (un fallo de la base) es
// un 500: nada que corregir en el pedido, y response.Error deja el detalle en el
// log y no lo manda al cliente.
func respuestaDeLaCancelacion(err error) (int, string, string) {
	if errors.Is(err, ErrSplitHasPayments) {
		return http.StatusConflict, "SPLIT_HAS_PAYMENTS",
			"the split already has payments and can no longer be cancelled"
	}
	for _, motivo := range []error{ErrGroupNotFound, ErrNotCreator, ErrNotActive} {
		if errors.Is(err, motivo) {
			return http.StatusBadRequest, "CANCEL_FAILED", motivo.Error()
		}
	}
	return http.StatusInternalServerError, "CANCEL_FAILED", err.Error()
}
