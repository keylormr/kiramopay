package loyalty

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/kiramopay/backend/internal/ledger"
)

// Contrato de los rechazos de un canje. Corre sin base de datos.
func TestRespuestaDelCanje(t *testing.T) {
	casos := []struct {
		err    error
		estado int
		codigo string
	}{
		{ErrSinFondosPromocion, http.StatusConflict, "LOYALTY_SIN_FONDOS"},
		{ErrPremioSinEntrega, http.StatusConflict, "LOYALTY_SIN_ENTREGA"},
		{ErrSinExistencias, http.StatusConflict, "LOYALTY_SIN_EXISTENCIAS"},
		{ledger.ErrCircuitoDeRevision, http.StatusForbidden, "REVIEW_ACCOUNT_LIMITED"},
		{errors.New("reward not found"), http.StatusBadRequest, "REDEEM_FAILED"},
	}
	for _, c := range casos {
		estado, codigo, mensaje := respuestaDelCanje(fmt.Errorf("post ledger: %w", c.err))
		if estado != c.estado || codigo != c.codigo || mensaje == "" {
			t.Errorf("%v: %d %s %q, se esperaba %d %s", c.err, estado, codigo, mensaje, c.estado, c.codigo)
		}
	}
}
