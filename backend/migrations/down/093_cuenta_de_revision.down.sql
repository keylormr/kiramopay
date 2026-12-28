-- Bajada de 093_cuenta_de_revision.sql
--
-- No baja si hay cuentas de revision: sin la marca, su dinero de prueba
-- quedaria en cuentas normales y podria salir hacia cualquiera.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM users WHERE cuenta_revision) THEN
        RAISE EXCEPTION 'hay cuentas de revision con dinero de prueba: la 093 no se puede revertir'
            USING ERRCODE = 'restrict_violation';
    END IF;
END
$$;

DROP TRIGGER IF EXISTS trg_users_cuenta_revision_fija ON users;
DROP FUNCTION IF EXISTS fn_users_cuenta_revision_fija();
ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_cuenta_revision;
ALTER TABLE users DROP COLUMN IF EXISTS cuenta_revision;

DELETE FROM ledger_accounts a
 WHERE a.code IN ('SYSTEM:REVIEW:CRC', 'SYSTEM:REVIEW:USD')
   AND NOT EXISTS (SELECT 1 FROM journal_entries je WHERE je.account_id = a.id);
