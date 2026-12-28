-- 093: la cuenta con la que las tiendas de aplicaciones revisan KiramoPay.
--
-- Google Play y App Store piden un usuario y una contrasena que sirvan siempre,
-- desde cualquier lugar y sin codigo de un solo uso. Esa cuenta tiene dinero de
-- prueba, y ese dinero no puede llegar a una persona de verdad ni mezclarse con
-- el suyo. La marca va en la fila de la persona, y el libro la mira en cada
-- asiento (internal/ledger/revision.go): una cuenta de revision solo mueve
-- dinero con otra cuenta de revision.
--
-- La marca se pone al crear la cuenta y no cambia nunca. Si se pudiera quitar,
-- el dinero de prueba quedaria suelto en una cuenta normal; si se pudiera poner,
-- una persona perderia el acceso a su dinero.
ALTER TABLE users ADD COLUMN IF NOT EXISTS cuenta_revision BOOLEAN NOT NULL DEFAULT false;

-- Ni administra ni entra sin contrasena.
ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_cuenta_revision;
ALTER TABLE users ADD CONSTRAINT chk_users_cuenta_revision
    CHECK (NOT cuenta_revision OR (role = 'user' AND NOT demo_login));

CREATE OR REPLACE FUNCTION fn_users_cuenta_revision_fija()
RETURNS TRIGGER AS $$
BEGIN
    IF NEW.cuenta_revision IS DISTINCT FROM OLD.cuenta_revision THEN
        RAISE EXCEPTION 'users.cuenta_revision se fija al crear la cuenta y no cambia'
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_users_cuenta_revision_fija ON users;
CREATE TRIGGER trg_users_cuenta_revision_fija
    BEFORE UPDATE OF cuenta_revision ON users
    FOR EACH ROW EXECUTE FUNCTION fn_users_cuenta_revision_fija();

-- De aqui sale el dinero de prueba. Su saldo, en negativo, es exactamente
-- cuanto se ha emitido en cada moneda, y tambien lo que hay en las billeteras de
-- revision, porque de ahi no sale. Por eso no toca la reserva ni el capital
-- propio (087): la prueba de reservas suma esta cuenta y el dinero de prueba se
-- cancela.
INSERT INTO ledger_accounts (code, type, currency, normal_balance, metadata) VALUES
    ('SYSTEM:REVIEW:CRC', 'suspense', 'CRC', 'credit', '{"desc":"Dinero de prueba de la cuenta de revision CRC"}'),
    ('SYSTEM:REVIEW:USD', 'suspense', 'USD', 'credit', '{"desc":"Dinero de prueba de la cuenta de revision USD"}')
ON CONFLICT (code) DO NOTHING;
