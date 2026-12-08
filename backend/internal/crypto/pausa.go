package crypto

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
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
//
// Igual que exigirComprasAbiertas, va DESPUES de reconocer el reintento: el
// envio que ya se hizo se contesta, porque no mueve nada nuevo.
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
