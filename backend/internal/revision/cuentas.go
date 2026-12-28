// Package revision mantiene la cuenta con la que Google Play y App Store
// revisan la app.
//
// Las dos tiendas piden un usuario y una contrasena que sirvan siempre, desde
// cualquier lugar y sin codigo de un solo uso. La cuenta entra como cualquier
// otra, con su contrasena; lo que tiene de distinto es el dinero:
//
//   - Es de prueba y no sale de aqui. El libro solo deja que se mueva entre las
//     cuentas de este paquete (internal/ledger/revision.go).
//   - Es poco. Todo el circuito junto tiene menos de lo que pide el segundo
//     factor en una sola operacion, asi que quien revisa nunca se encuentra con
//     un codigo que no puede recibir, y no hizo falta ninguna excepcion.
//
// Se enciende con REVIEW_ACCOUNT_USERNAME y REVIEW_ACCOUNT_PASSWORD, y se apaga
// borrando cualquiera de las dos y volviendo a desplegar. Ninguno de los dos
// valores se escribe en el repo, que es publico: con el nombre a la vista,
// cualquiera pausaria la entrada con cinco contrasenas equivocadas.
package revision

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kiramopay/backend/internal/kyc"
	"github.com/kiramopay/backend/internal/user"
	"github.com/kiramopay/backend/pkg/hash"
)

// Los ids son fijos: es como el arranque encuentra lo que ya creo.
const (
	// CuentaID es la cuenta con la que entra quien revisa.
	CuentaID = "7e570000-0000-4000-8000-000000000001"
	// ContactoID es a quien le puede enviar dinero, dividirle una cuenta o
	// proponerle un acuerdo. No tiene usuario y su contrasena no la sabe nadie.
	ContactoID = "7e570000-0000-4000-8000-000000000002"
	// ComercioID es donde puede pagar con QR. Su dueno es el contacto.
	ComercioID = "7e570000-0000-4000-8000-000000000003"

	codigoCRC = "7e570001-0000-4000-8000-000000000004"
	codigoUSD = "7e570002-0000-4000-8000-000000000005"
)

// Los QR del comercio de prueba. Van impresos en las instrucciones para quien
// revisa (public/review/), por eso no cambian. Que se conozcan no importa: una
// persona de verdad que los escanee no puede pagar ahi.
const (
	QRDelComercioCRC = "KP:merchant_dynamic:7e570001:0:CRC:i7e57c0de0000000000000001"
	QRDelComercioUSD = "KP:merchant_dynamic:7e570002:0:USD:i7e57c0de0000000000000002"
)

const (
	nombreDelContacto  = "Test Contact"
	nombreDelComercio  = "Test Store"
	telefonoDeContacto = "+50680000092"
)

// objetivos es el dinero de prueba que existe en cada moneda, en centimos y en
// centavos: 80.000 colones y 100 dolares. Por debajo de mfa.UmbralCRC y
// mfa.UmbralUSD; lo comprueba TestElCircuitoNuncaLlegaAlSegundoFactor.
var objetivos = []struct {
	moneda string
	monto  int64
}{
	{"CRC", 8_000_000},
	{"USD", 10_000},
}

// crear escribe todo el circuito en una sola transaccion: las dos personas, sus
// billeteras, el contacto guardado, el comercio y sus QR. O queda entero o no
// queda nada.
func (s *Service) crear(ctx context.Context) error {
	hashCuenta, err := hash.HashPin(s.cfg.Contrasena)
	if err != nil {
		return fmt.Errorf("cifrar la contrasena: %w", err)
	}
	azar := make([]byte, 32)
	if _, err := rand.Read(azar); err != nil {
		return err
	}
	hashContacto, err := hash.HashPin(base64.RawURLEncoding.EncodeToString(azar))
	if err != nil {
		return fmt.Errorf("cifrar la contrasena del contacto: %w", err)
	}
	// La cedula y el telefono tambien sirven para entrar, y sus intentos fallidos
	// cuentan contra la cuenta. Por eso los de quien revisa son al azar y no una
	// constante de este archivo. La cedula del contacto tambien: con una conocida,
	// cualquiera podria registrarla antes y la cuenta no se crearia nunca.
	cedula, err := cedulaDePrueba()
	if err != nil {
		return err
	}
	cedulaDelContacto, err := cedulaDePrueba()
	if err != nil {
		return err
	}
	telefono, err := telefonoDePrueba()
	if err != nil {
		return err
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	delContacto, err := s.telefonoLibreParaElContacto(ctx, tx)
	if err != nil {
		return err
	}
	personas := []struct {
		id, cedula, telefono, nombre, apellido, hash, usuario string
	}{
		{CuentaID, cedula, telefono, "App", "Reviewer", hashCuenta, s.cfg.Usuario},
		{ContactoID, cedulaDelContacto, delContacto, "Test", "Contact", hashContacto, ""},
	}
	topes := kyc.LevelLimits[kyc.LevelComplete]
	for _, p := range personas {
		// El telefono va verificado: si no, la app le pediria a quien revisa el
		// codigo que no puede recibir.
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, cedula_enc, cedula_hash, phone_enc, phone_hash, phone_verified,
			                   first_name, last_name, password_hash, status, kyc_level, kyc_status,
			                   referral_code, username, language, cuenta_revision)
			VALUES ($1, fn_pii_encrypt($2), fn_pii_hmac($2), fn_pii_encrypt($3), fn_pii_hmac($3), true,
			        $4, $5, $6, 'active', $7, 'verified', $8, NULLIF($9, ''), 'en', true)`,
			p.id, p.cedula, p.telefono, p.nombre, p.apellido, p.hash, kyc.LevelComplete,
			user.NewReferralCode(), p.usuario,
		); err != nil {
			return fmt.Errorf("crear la persona: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO wallets (id, user_id, balance_crc, balance_usd,
			                     daily_limit, monthly_limit, daily_limit_usd, monthly_limit_usd)
			VALUES ($1, $2, 0, 0, $3, $4, $5, $6)`,
			uuid.NewString(), p.id, topes.DailyMinor, topes.MonthlyMinor, topes.DailyMinorUSD, topes.MonthlyMinorUSD,
		); err != nil {
			return fmt.Errorf("crear la billetera: %w", err)
		}
	}

	// Comision cero: una comision saldria del circuito hacia los ingresos de
	// KiramoPay, y el libro la rechazaria.
	if _, err := tx.Exec(ctx, `
		INSERT INTO qr_merchants (id, user_id, name, description, category, qr_code, active,
		                          legal_name, verification_status, commission_bps, primera_aprobacion_at)
		VALUES ($1, $2, $3, 'Store for app review', 'retail', 'MRC-7e570000', true,
		        $3, 'verified', 0, NOW())`,
		ComercioID, ContactoID, nombreDelComercio,
	); err != nil {
		return fmt.Errorf("crear el comercio: %w", err)
	}
	for _, c := range []struct{ id, moneda, datos string }{
		{codigoCRC, "CRC", QRDelComercioCRC},
		{codigoUSD, "USD", QRDelComercioUSD},
	} {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qr_payment_codes (id, creator_id, type, amount, currency, merchant_id, qr_data, single_use, status)
			VALUES ($1, $2, 'merchant_dynamic', 0, $3, $4, $5, false, 'active')`,
			c.id, ContactoID, c.moneda, ComercioID, c.datos,
		); err != nil {
			return fmt.Errorf("crear el QR del comercio: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// telefonoLibreParaElContacto devuelve el telefono que dicen los textos de las
// tiendas o, si alguien ya se registro con el, otro al azar. Es un numero que se
// lee en el repo: no puede depender de el que la cuenta exista.
func (s *Service) telefonoLibreParaElContacto(ctx context.Context, tx pgx.Tx) (string, error) {
	telefono := telefonoDeContacto
	var ocupado bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM users WHERE phone_hash = fn_pii_hmac($1))`, telefono,
	).Scan(&ocupado); err != nil {
		return "", fmt.Errorf("buscar el telefono del contacto: %w", err)
	}
	if !ocupado {
		return telefono, nil
	}
	telefono, err := telefonoDePrueba()
	if err != nil {
		return "", err
	}
	s.log.Warn("cuenta de revision: el telefono del contacto de prueba ya era de otra cuenta; hay que cambiarlo en los textos de las tiendas",
		"telefono_nuevo", telefono)
	return telefono, nil
}

// guardarContacto deja al contacto de prueba entre los contactos de quien
// revisa, para que no tenga que escribir un telefono. Si lo borro, vuelve. Va
// con el +506, como los que guarda la app: con otra forma, agregarlo a mano lo
// dejaria dos veces.
func (s *Service) guardarContacto(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sinpe_contacts (user_id, phone, name, is_favorite)
		SELECT $1::uuid, fn_pii_decrypt(phone_enc), $3::text, true
		  FROM users WHERE id = $2
		ON CONFLICT (user_id, phone) DO NOTHING`,
		CuentaID, ContactoID, nombreDelContacto)
	if err != nil {
		return fmt.Errorf("guardar el contacto de prueba: %w", err)
	}
	return nil
}

// cedulaDePrueba arma una cedula que no puede ser de nadie: las de Costa Rica no
// empiezan por cero.
func cedulaDePrueba() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(90_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("0%08d", n.Int64()+10_000_000), nil
}

// telefonoDePrueba arma un telefono que no es de nadie: el codigo 800 es el del
// cobro revertido (Plan Nacional de Numeracion, articulo 12) y la UIT lista el
// bloque 8000 0000 a 8099 9999 sin asignar a ningun operador. Evita el del
// contacto.
func telefonoDePrueba() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(90_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("+506800%05d", n.Int64()+10_000), nil
}

// errOtraCuenta: el nombre de usuario de la variable ya es de otra persona.
var errOtraCuenta = errors.New("REVIEW_ACCOUNT_USERNAME ya lo usa otra cuenta; hay que elegir otro")
