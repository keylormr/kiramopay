package auth

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/kiramopay/backend/internal/user"
)

// Contrato de POST /auth/change-password: cada rechazo con su estado y su
// codigo, y lo que no se reconoce es un 500. Corre sin base de datos.
func TestChangePasswordErrorResponse_Contrato(t *testing.T) {
	casos := []struct {
		err    error
		estado int
		codigo string
	}{
		{ErrCuentaDeDemostracion, http.StatusForbidden, "DEMO_ACCOUNT"},
		{user.ErrCuentaDeRevision, http.StatusForbidden, "REVIEW_ACCOUNT_LIMITED"},
		{ErrContrasenaActualIncorrecta, http.StatusBadRequest, "CURRENT_PASSWORD_INVALID"},
		{ErrContrasenaNuevaIgual, http.StatusBadRequest, "PASSWORD_UNCHANGED"},
		{ErrCambioDeContrasenaEnPausa, http.StatusLocked, "PASSWORD_CHANGE_LOCKED"},
		{errors.New("conn reset"), http.StatusInternalServerError, "CHANGE_PASSWORD_FAILED"},
	}
	for _, c := range casos {
		estado, codigo, mensaje := changePasswordErrorResponse(fmt.Errorf("change password: %w", c.err))
		if estado != c.estado || codigo != c.codigo || mensaje == "" {
			t.Errorf("%v: %d %s %q, se esperaba %d %s", c.err, estado, codigo, mensaje, c.estado, c.codigo)
		}
	}
}
