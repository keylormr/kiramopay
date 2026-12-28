package crypto

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/kiramopay/backend/internal/ledger"
	"github.com/kiramopay/backend/internal/qrpayment"
)

// La pausa de compras.
//
// Comprar, convertir y apartar para staking anotan cripto en una fila que no
// tiene nada detras: no vive en ninguna cadena (ver envio.go), nadie la entrega
// y el rendimiento del staking no se acredita. Es la misma politica que los
// convenios de recibos y los cobros del marketplace: lo que nadie entrega no se
// cobra. Por eso en produccion estas tres operaciones se rechazan.
//
// Vender y retirar del staking siguen abiertos a proposito: la pausa no puede
// dejar a nadie sin salida de lo que ya tiene.

// Disponibilidad le dice a la pantalla, antes de ofrecer nada, si esta cuenta
// puede comprar, convertir y apartar, si ve la billetera propia
// (billetera_propia.go) y si ve la boveda de herencia (herencia.go).
type Disponibilidad struct {
	PurchasesActive        bool `json:"purchases_active"`
	SelfCustodyActive      bool `json:"self_custody_active"`
	InheritanceVaultActive bool `json:"inheritance_vault_active"`
}

// ComprasAbiertas dice si esta cuenta puede comprar, convertir y apartar. Las
// cuentas de demostracion (users.demo_login) siguen abiertas para poder
// ensenar la funcion.
func (s *Service) ComprasAbiertas(ctx context.Context, userID string) (bool, error) {
	if !s.comprasEnPausa {
		return true, nil
	}
	return s.repo.EsCuentaDemo(ctx, userID)
}

// exigirComprasAbiertas va DESPUES de reconocer el reintento de una operacion
// que ya se hizo: la respuesta que se perdio antes de la pausa se contesta
// igual, porque no abre nada nuevo.
func (s *Service) exigirComprasAbiertas(ctx context.Context, userID string) error {
	abiertas, err := s.ComprasAbiertas(ctx, userID)
	if err != nil {
		return err
	}
	if !abiertas {
		return ErrComprasEnPausa
	}
	return nil
}

// exigirDestinoPermitido junta los dos rechazos de un envio que dependen de
// quien envia y quien recibe.
//
// Igual que exigirComprasAbiertas, va DESPUES de reconocer el reintento: el
// envio que ya se hizo se contesta, porque no mueve nada nuevo.
func (s *Service) exigirDestinoPermitido(ctx context.Context, deQuien, aQuien string) error {
	if err := s.exigirMismoCircuito(ctx, deQuien, aQuien); err != nil {
		return err
	}
	return s.exigirQueLaDemoNoSalga(ctx, deQuien, aQuien)
}

// exigirMismoCircuito es para el cripto lo que el candado del libro es para el
// dinero (ledger/revision.go): la cuenta con la que revisan las tiendas solo
// envia y recibe dentro de su circuito. El cripto no pasa por el libro, asi que
// se comprueba aqui.
//
// Quien le envia desde afuera recibe lo mismo que con un codigo que no sirve:
// no tiene por que saber que esa cuenta es la de revision.
func (s *Service) exigirMismoCircuito(ctx context.Context, deQuien, aQuien string) error {
	envia, err := s.repo.EsCuentaDeRevision(ctx, deQuien)
	if err != nil {
		return err
	}
	recibe, err := s.repo.EsCuentaDeRevision(ctx, aQuien)
	if err != nil {
		return err
	}
	switch {
	case envia == recibe:
		return nil
	case envia:
		return ledger.ErrCircuitoDeRevision
	default:
		return qrpayment.ErrQRInvalido
	}
}

// exigirQueLaDemoNoSalga rechaza el envio de una cuenta de demostracion a una
// que no lo es.
//
// La cuenta de demostracion compra con la pausa encendida, y lo que compra no
// tiene nada detras. Si pudiera enviarselo a una cuenta normal, esa lo vende
// por colones, porque vender sigue abierto para todos: seria dinero que nace
// de la nada en una cuenta real. De demostracion a demostracion sigue abierto
// para ensenar el envio, y de una cuenta normal a cualquiera tambien.
//
// No depende de la pausa: lo que una cuenta de demostracion ya tiene se compro
// igual sin respaldo, y seguiria sin tenerlo el dia que la pausa se levante.
func (s *Service) exigirQueLaDemoNoSalga(ctx context.Context, deQuien, aQuien string) error {
	demo, err := s.repo.EsCuentaDemo(ctx, deQuien)
	if err != nil || !demo {
		return err
	}
	destinoDemo, err := s.repo.EsCuentaDemo(ctx, aQuien)
	if err != nil {
		return err
	}
	if !destinoDemo {
		return ErrEnvioDeDemoAFuera
	}
	return nil
}

// EsCuentaDemo dice si la cuenta esta marcada como de demostracion. Una cuenta
// que no existe no lo es.
func (r *Repository) EsCuentaDemo(ctx context.Context, userID string) (bool, error) {
	var demo bool
	err := r.db.QueryRow(ctx, `SELECT demo_login FROM users WHERE id = $1`, userID).Scan(&demo)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return demo, err
}

// EsCuentaDeRevision dice si la cuenta es de las que usan las tiendas para
// revisar la app. Una cuenta que no existe no lo es.
func (r *Repository) EsCuentaDeRevision(ctx context.Context, userID string) (bool, error) {
	var revision bool
	err := r.db.QueryRow(ctx, `SELECT cuenta_revision FROM users WHERE id = $1`, userID).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return revision, err
}
