package payout

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kiramopay/backend/internal/ledger"
)

// La cuenta de revision no retira: su dinero es de prueba.
func TestEscribirError_LaCuentaDeRevision(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Handler{}).writeError(rec, fmt.Errorf("create payout: %w", ledger.ErrCircuitoDeRevision))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"REVIEW_ACCOUNT_LIMITED"`) {
		t.Fatalf("%d %s, se esperaba 403 REVIEW_ACCOUNT_LIMITED", rec.Code, rec.Body.String())
	}
}
