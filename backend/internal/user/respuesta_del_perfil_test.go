package user

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// Contrato de PATCH /users/me: cada rechazo con su estado y su codigo, y lo que no
// se reconoce es un 500. Corre sin base de datos.
func TestRespuestaDelPerfil(t *testing.T) {
	casos := []struct {
		err    error
		estado int
		codigo string
	}{
		{ErrCuentaDeDemostracion, http.StatusForbidden, "DEMO_ACCOUNT"},
		{ErrCuentaDeRevision, http.StatusForbidden, "REVIEW_ACCOUNT_LIMITED"},
		{ErrContrasenaRequerida, http.StatusForbidden, "PASSWORD_REQUIRED"},
		{errors.New("conn reset"), http.StatusInternalServerError, "UPDATE_FAILED"},
	}
	for _, c := range casos {
		estado, codigo, mensaje := respuestaDelPerfil(fmt.Errorf("update profile: %w", c.err))
		if estado != c.estado || codigo != c.codigo || mensaje == "" {
			t.Errorf("%v: %d %s %q, se esperaba %d %s", c.err, estado, codigo, mensaje, c.estado, c.codigo)
		}
	}
}
