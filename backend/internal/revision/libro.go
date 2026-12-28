package revision

import (
	"context"
	"fmt"
)

// El cierre del libro.
//
// Lo que encierra el dinero de prueba es un candado del programa
// (internal/ledger/revision.go), y una version de la API anterior a esta cuenta
// no lo tiene: ahi Test Contact y Test Store serian una persona y un comercio
// comunes, y aceptarian el pago de cualquiera. Lo que esas versiones si respetan
// es una cuenta del libro cerrada (ledger_accounts.closed_at, migracion 077):
// nada se asienta en ella. Por eso apagar cierra las de los tres.
//
// Es la misma marca que pone la eliminacion de cuenta. Aqui solo se escribe en
// las filas de los ids fijos y con users.cuenta_revision: la de una persona que
// elimino su cuenta no se toca nunca.

// sqlLibroCerrado dice si la cuenta esta apagada segun el libro. Mira al
// contacto y al comercio y no a la cuenta de quien revisa, porque esa tambien la
// cierra la eliminacion de cuenta, que quien revisa puede probar encendida.
const sqlLibroCerrado = `EXISTS (SELECT 1 FROM ledger_accounts
	WHERE closed_at IS NOT NULL
	  AND (user_id = '` + ContactoID + `' OR merchant_id = '` + ComercioID + `'))`

// cerrarLibro cierra las cuentas de los tres en las dos monedas. Las que no
// existen todavia se crean cerradas: el libro crea al vuelo la que falta, y la
// crearia abierta con el primer pago. Es una sola sentencia, asi que se cierran
// todas o ninguna, y una que ya estaba cerrada conserva su fecha.
func (s *Service) cerrarLibro(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO ledger_accounts (code, type, user_id, merchant_id, currency, normal_balance, closed_at)
		SELECT d.codigo || ':' || v.moneda, d.tipo, d.user_id, d.merchant_id, v.moneda, 'credit', NOW()
		  FROM (SELECT 'USER:' || u.id::text AS codigo, 'user_wallet' AS tipo,
		               u.id AS user_id, NULL::uuid AS merchant_id
		          FROM users u
		         WHERE u.id IN ($1::uuid, $2::uuid) AND u.cuenta_revision
		        UNION ALL
		        SELECT 'MERCHANT:' || m.id::text, 'merchant_wallet', NULL::uuid, m.id
		          FROM qr_merchants m JOIN users u ON u.id = m.user_id
		         WHERE m.id = $3::uuid AND u.cuenta_revision) AS d,
		       (VALUES ('CRC'), ('USD')) AS v(moneda)
		ON CONFLICT (code) DO UPDATE SET closed_at = EXCLUDED.closed_at
		 WHERE ledger_accounts.closed_at IS NULL`,
		CuentaID, ContactoID, ComercioID,
	); err != nil {
		return fmt.Errorf("cerrar el libro de la cuenta de revision: %w", err)
	}
	return nil
}

// abrirLibro reabre lo que cerro cerrarLibro, tambien en una sola sentencia. Si
// quien revisa pidio eliminar la cuenta, las suyas siguen cerradas: las reabre
// quien cancela la eliminacion (Eliminacion.Reactivar).
func (s *Service) abrirLibro(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `
		UPDATE ledger_accounts SET closed_at = NULL
		 WHERE closed_at IS NOT NULL AND currency IN ('CRC', 'USD')
		   AND (user_id IN (SELECT u.id FROM users u
		                     WHERE u.id IN ($1::uuid, $2::uuid) AND u.cuenta_revision
		                       AND u.deletion_requested_at IS NULL)
		        OR merchant_id IN (SELECT m.id FROM qr_merchants m JOIN users u ON u.id = m.user_id
		                            WHERE m.id = $3::uuid AND u.cuenta_revision))`,
		CuentaID, ContactoID, ComercioID,
	); err != nil {
		return fmt.Errorf("reabrir el libro de la cuenta de revision: %w", err)
	}
	return nil
}
