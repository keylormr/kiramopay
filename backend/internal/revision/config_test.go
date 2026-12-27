package revision

import (
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/kiramopay/backend/internal/mfa"
	"github.com/kiramopay/backend/internal/sinpe"
	"github.com/kiramopay/backend/pkg/validator"
)

const (
	usuarioDePrueba    = "revisor.pruebas"
	contrasenaDePrueba = "Solo-Para-Pruebas-1"
)

// Quien revisa no puede recibir un codigo. Lo que lo garantiza es que en todo el
// circuito haya menos dinero del que pide el segundo factor en una operacion:
// ni juntando lo que el contacto y el comercio le devuelven llega a ese monto.
func TestElCircuitoNuncaLlegaAlSegundoFactor(t *testing.T) {
	reja := mfa.NewService(nil, nil)
	umbrales := map[string]int64{"CRC": mfa.UmbralCRC, "USD": mfa.UmbralUSD}
	vistas := map[string]bool{}
	for _, o := range objetivos {
		vistas[o.moneda] = true
		if reja.IsMFARequired(o.monto, o.moneda) {
			t.Errorf("%s: mover los %d de prueba juntos pediria segundo factor", o.moneda, o.monto)
		}
		// Sin esto, la prueba de arriba pasaria tambien con una reja apagada.
		if !reja.IsMFARequired(umbrales[o.moneda], o.moneda) {
			t.Errorf("%s: el umbral %d no pide segundo factor; esta prueba no esta midiendo nada", o.moneda, umbrales[o.moneda])
		}
	}
	if !vistas["CRC"] || !vistas["USD"] {
		t.Errorf("faltan monedas en el dinero de prueba: %v", vistas)
	}
	if objetivos[0].moneda != "CRC" || objetivos[0].monto >= sinpe.MFAThresholdCRC {
		t.Errorf("el dinero de prueba en colones llega al umbral que cita sinpe (%d)", int64(sinpe.MFAThresholdCRC))
	}
}

func TestCuandoQuedaEncendida(t *testing.T) {
	casos := []struct {
		nombre              string
		usuario, contrasena string
		encendida, conAviso bool
	}{
		{"sin configurar", "", "", false, false},
		{"solo el usuario", usuarioDePrueba, "", false, true},
		{"solo la contrasena", "", contrasenaDePrueba, false, true},
		{"las dos", usuarioDePrueba, contrasenaDePrueba, true, false},
		{"con espacios y saltos al pegar", "  Revisor.Pruebas \n", " " + contrasenaDePrueba + "\n", true, false},
		{"solo espacios", "  ", "\n", false, false},
		{"usuario reservado", "admin", contrasenaDePrueba, false, true},
		{"usuario con la marca", "kiramo-review", contrasenaDePrueba, false, true},
		{"usuario con forma de correo", "revisor@ejemplo.com", contrasenaDePrueba, false, true},
		{"contrasena debil", usuarioDePrueba, "12345678", false, true},
	}
	for _, c := range casos {
		t.Run(c.nombre, func(t *testing.T) {
			s := NewService(nil, Config{Usuario: c.usuario, Contrasena: c.contrasena}, Options{Logger: slog.New(slog.DiscardHandler)})
			encendida, porque := s.cfg.encendida()
			if encendida != c.encendida || (porque != "") != c.conAviso {
				t.Fatalf("encendida = %v, motivo = %q", encendida, porque)
			}
			// El motivo va al log: nombra la variable, nunca su valor.
			if c.contrasena != "" && strings.TrimSpace(c.contrasena) != "" && strings.Contains(porque, strings.TrimSpace(c.contrasena)) {
				t.Fatalf("el motivo trae la contrasena")
			}
		})
	}
}

// La cedula y el telefono tienen la forma que exige la app y no pueden ser de
// nadie. Y cambian de una vez a otra: si fueran una constante del repo, servirian
// para pausarle la entrada a quien revisa.
func TestLaIdentidadDePruebaNoEsDeNadie(t *testing.T) {
	cedulas, telefonos := map[string]bool{}, map[string]bool{}
	for range 50 {
		c, err := cedulaDePrueba()
		if err != nil {
			t.Fatal(err)
		}
		if verr := validator.ValidateCedula(c); verr != nil || len(c) != 9 || c[0] != '0' {
			t.Fatalf("cedula %q: %v", c, verr)
		}
		p, err := telefonoDePrueba()
		if err != nil {
			t.Fatal(err)
		}
		if verr := validator.ValidatePhone(p); verr != nil || !strings.HasPrefix(p, "+506800") || p == "+506"+telefonoDeContacto {
			t.Fatalf("telefono %q: %v", p, verr)
		}
		cedulas[c], telefonos[p] = true, true
	}
	if len(cedulas) < 10 || len(telefonos) < 10 {
		t.Fatalf("salen siempre iguales: %d cedulas y %d telefonos distintos de 50", len(cedulas), len(telefonos))
	}
}

// Los QR del comercio van impresos en las instrucciones de las tiendas. Si esta
// prueba falla, hay que volver a generar public/review/ y actualizar el texto que
// ya esta en las dos consolas.
func TestLosQRImpresosNoCambian(t *testing.T) {
	forma := regexp.MustCompile(`^KP:merchant_dynamic:[0-9a-f]{8}:0:(CRC|USD):i[0-9a-f]{24}$`)
	for esperado, real := range map[string]string{
		"KP:merchant_dynamic:7e570001:0:CRC:i7e57c0de0000000000000001": QRDelComercioCRC,
		"KP:merchant_dynamic:7e570002:0:USD:i7e57c0de0000000000000002": QRDelComercioUSD,
	} {
		if real != esperado {
			t.Errorf("QR = %q, los impresos dicen %q", real, esperado)
		}
		if !forma.MatchString(real) {
			t.Errorf("QR = %q no tiene la forma de un codigo fijo de comercio", real)
		}
	}
	if QRDelComercioCRC[20:28] != codigoCRC[:8] || QRDelComercioUSD[20:28] != codigoUSD[:8] {
		t.Error("el payload no lleva el id de su fila")
	}
}
