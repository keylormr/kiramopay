package payment

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kiramopay/backend/internal/ledger"
)

// La cuenta de revision no paga recibos ni recarga: ese dinero saldria de su
// circuito.
func TestResponderRechazo_LaCuentaDeRevision(t *testing.T) {
	for _, generico := range []string{"PAYMENT_FAILED", "RECHARGE_FAILED"} {
		rec := httptest.NewRecorder()
		responderRechazo(rec, fmt.Errorf("create transaction: %w", ledger.ErrCircuitoDeRevision), generico)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"REVIEW_ACCOUNT_LIMITED"`) {
			t.Errorf("%s: %d %s, se esperaba 403 REVIEW_ACCOUNT_LIMITED", generico, rec.Code, rec.Body.String())
		}
	}
}
