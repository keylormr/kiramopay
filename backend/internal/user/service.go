package user

import (
	"context"
	"errors"
	"fmt"
	"github.com/kiramopay/backend/internal/notification"
	"github.com/kiramopay/backend/pkg/hash"
	"strings"
)

type Service struct {
	repo *Repository
	// entradaSinContrasena es DEMO_LOGIN_ENABLED: con ella encendida, las cuentas
	// marcadas con demo_login entran sin contrasena y el perfil lo dice.
	entradaSinContrasena bool
}

func NewService(repo *Repository) *Service {
	return &Service{repo: repo}
}

// ConEntradaDeDemostracion le dice al servicio si el servidor tiene encendida la
// entrada sin contrasena (DEMO_LOGIN_ENABLED), para que el perfil diga que
// cuentas la usan. Apagada por defecto: sin llamarlo, nadie figura como que entra
// sin contrasena.
func (s *Service) ConEntradaDeDemostracion(encendida bool) *Service {
	s.entradaSinContrasena = encendida
	return s
}

func (s *Service) GetProfile(ctx context.Context, userID string) (*UserRecord, error) {
	u, err := s.repo.FindByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("user not found")
	}
	u.MarcarEntradaSinContrasena(s.entradaSinContrasena)
	return u, nil
}

// ErrCuentaDeDemostracion: se intento cambiar la identidad o las credenciales
// de una cuenta que entra SIN CONTRASENA (users.demo_login).
//
// Esto corta una cadena concreta de tres pasos: quien entra sin contrasena
// cambia el correo de la cuenta, pide un enlace de recuperacion —que se manda
// al correo que este en la fila—, y se queda con la contrasena. A partir de
// ahi la cuenta es suya PARA SIEMPRE: apagar la bandera de demostracion ya no
// la recupera. Una cuenta de demostracion es un accesorio, no la cuenta de una
// persona: no tiene por que poder cambiar su propia identidad.
var ErrCuentaDeDemostracion = errors.New("una cuenta de demostracion no puede cambiar su identidad ni su contrasena")

// ErrCuentaDeRevision: se intento cambiar la identidad o la contrasena de la
// cuenta con la que revisan las tiendas. La usan varias personas que no se
// conocen: si una le cambia la contrasena, la siguiente no entra y la app se
// rechaza por credenciales que no sirven. Su contrasena la fija el servidor
// (internal/revision).
var ErrCuentaDeRevision = errors.New("the review account cannot change its identity or its password")

// ErrContrasenaRequerida: se intento cambiar el correo sin presentar la
// contrasena vigente, o presentando una equivocada.
var ErrContrasenaRequerida = errors.New("se requiere la contrasena vigente para cambiar el correo")

// ErrIdiomaInvalido: el idioma no es uno de los de la app.
var ErrIdiomaInvalido = errors.New("idioma no soportado")

// SetLanguage guarda el idioma en que la persona usa la app, con el que el
// servidor escribe sus avisos y sus push. No es un dato de identidad: lo puede
// guardar tambien una cuenta de demostracion, que no puede cambiar sus datos.
func (s *Service) SetLanguage(ctx context.Context, userID, idioma string) error {
	if !notification.IdiomaValido(idioma) {
		return ErrIdiomaInvalido
	}
	return s.repo.SetLanguage(ctx, userID, idioma)
}

func (s *Service) UpdateProfile(ctx context.Context, userID string, req *UpdateProfileRequest) (*UserRecord, error) {
	actual, err := s.repo.FindByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("user not found")
	}
	if actual.DemoLogin {
		return nil, ErrCuentaDeDemostracion
	}
	if actual.CuentaRevision {
		return nil, ErrCuentaDeRevision
	}
	// Cambiar el correo exige la contrasena vigente. Es el destino del enlace de
	// recuperacion: quien lo cambia puede fijarse una contrasena nueva y quedarse
	// con la cuenta, expulsando al duenno (el reset revoca todas sus sesiones).
	// El resto de los campos del perfil no mueven esa puerta y siguen sin pedir
	// nada.
	if req.Email != nil && strings.TrimSpace(*req.Email) != actual.Email {
		valido, err := hash.VerifyPin(req.CurrentPassword, actual.PasswordHash)
		if err != nil || !valido {
			return nil, ErrContrasenaRequerida
		}
	}
	if err := s.repo.UpdateProfile(ctx, userID, req); err != nil {
		return nil, fmt.Errorf("update profile: %w", err)
	}
	actualizado, err := s.repo.FindByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	actualizado.MarcarEntradaSinContrasena(s.entradaSinContrasena)
	return actualizado, nil
}
