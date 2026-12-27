// Package testutil provides helpers for integration tests.
// Tests require a running PostgreSQL and Redis. Set TEST_DB_DSN and TEST_REDIS_ADDR
// environment variables, or use the defaults (localhost with docker-compose).
package testutil

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// testPIIKey is the fixed PII encryption key for tests, set as the
// kiramopay.encryption_key GUC on every connection so pgcrypto fn_pii_* work.
const testPIIKey = "test-pii-encryption-key-0123456789ab"

// configDePrueba arma la configuracion del pool contra la base de pruebas.
func configDePrueba(t *testing.T) *pgxpool.Config {
	t.Helper()

	dsn := os.Getenv("TEST_DB_DSN")
	if dsn == "" {
		dsn = "postgres://kiramopay:kiramopay_dev@localhost:5432/kiramopay_test?sslmode=disable"
	}

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Skipf("Skipping integration test: cannot parse test DB DSN: %v", err)
	}
	// Set the PII encryption GUC per connection so pgcrypto fn_pii_* can
	// encrypt/decrypt user PII (mirrors the app's NewPostgresPool AfterConnect).
	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SELECT set_config('kiramopay.encryption_key', $1, false)`, testPIIKey)
		return err
	}
	return poolCfg
}

// PoolTrazado devuelve OTRO pool contra la misma base de pruebas, con un
// trazador de consultas puesto. No crea el esquema ni trunca nada: de eso se
// encarga TestDB, y volver a llamarlo dentro de la misma prueba borraria lo que
// ya se monto.
//
// Sirve para las pruebas que necesitan meterse ENTRE dos consultas sueltas de
// un servicio. Cuando el defecto es el ORDEN en que se leen dos cosas, ningun
// estado inicial lo distingue —los dos ordenes contestan igual sobre una base
// quieta—; lo unico que lo distingue es que algo confirme justo en el medio, y
// eso hay que provocarlo desde afuera, sin tocar el codigo de produccion.
func PoolTrazado(t *testing.T, trazador pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	poolCfg := configDePrueba(t)
	poolCfg.ConnConfig.Tracer = trazador
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Skipf("Skipping integration test: cannot connect to test DB: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("Skipping integration test: cannot ping test DB: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestDB returns a pgxpool connected to the test database.
// It creates all tables and truncates them after the test.
func TestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	poolCfg := configDePrueba(t)
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Skipf("Skipping integration test: cannot connect to test DB: %v", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("Skipping integration test: cannot ping test DB: %v", err)
	}

	if err := asegurarEsquema(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("Failed to create schema: %v", err)
	}

	if err := truncateAll(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("Failed to reset test DB: %v", err)
	}

	t.Cleanup(func() {
		if err := truncateAll(context.Background(), pool); err != nil {
			t.Errorf("cleanup: failed to reset test DB: %v", err)
		}
		pool.Close()
	})

	return pool
}

// TestRedis returns a Redis client connected to the test instance.
func TestRedis(t *testing.T) *redis.Client {
	t.Helper()

	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}

	client := redis.NewClient(&redis.Options{
		Addr: addr,
		DB:   15,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		client.Close()
		t.Skipf("Skipping integration test: cannot connect to Redis: %v", err)
	}

	client.FlushDB(ctx)

	t.Cleanup(func() {
		client.FlushDB(context.Background())
		client.Close()
	})

	return client
}

var (
	esquemaMu    sync.Mutex
	esquemaListo bool
)

// asegurarEsquema crea el esquema de pruebas UNA vez por proceso de prueba, no
// una por cada TestDB.
//
// createSchema son varios cientos de sentencias (79 tablas, 87 ALTER, indices,
// funciones y disparadores) que se volvian a correr enteras al arrancar cada
// prueba aunque el esquema ya estuviera: son idempotentes, asi que no cambiaban
// nada, pero cada una toma sus candados y escribe en el catalogo. Entre pruebas
// lo que hay que dejar limpio son los DATOS (truncateAll), no el esquema.
//
// Es un sync.Once que reintenta: si la primera creacion falla, la siguiente
// prueba lo vuelve a intentar en vez de quedarse sin esquema por el resto del
// proceso.
//
// Cada paquete de prueba es su propio proceso (go test ./internal/... -p 1), asi
// que el esquema se aplica una vez por paquete y un cambio en este archivo
// llega siempre. Lo que una prueba cambie del esquema a proposito (renombrar una
// tabla, crear un disparador) lo tiene que deshacer ella en su t.Cleanup, como ya
// hacen las que lo necesitan: ya no hay un TestDB que lo repare al arrancar la
// siguiente.
func asegurarEsquema(ctx context.Context, pool *pgxpool.Pool) error {
	esquemaMu.Lock()
	defer esquemaMu.Unlock()
	if esquemaListo {
		return nil
	}
	if err := createSchema(ctx, pool); err != nil {
		return err
	}
	esquemaListo = true
	return nil
}

func createSchema(ctx context.Context, pool *pgxpool.Pool) error {
	schema := `
	CREATE EXTENSION IF NOT EXISTS "pgcrypto";

	-- PII-at-rest helpers (mirror migration 024). The encryption key is read from
	-- the kiramopay.encryption_key GUC, set per connection in TestDB.
	CREATE OR REPLACE FUNCTION fn_encryption_key() RETURNS TEXT AS $FN$
	DECLARE k TEXT;
	BEGIN
		BEGIN k := current_setting('kiramopay.encryption_key'); EXCEPTION WHEN OTHERS THEN k := NULL; END;
		IF k IS NULL OR length(k) < 32 THEN RAISE EXCEPTION 'kiramopay.encryption_key not set'; END IF;
		RETURN k;
	END; $FN$ LANGUAGE plpgsql STABLE;

	CREATE OR REPLACE FUNCTION fn_pii_hmac(p_value TEXT) RETURNS VARCHAR(64) AS $FN$
		SELECT encode(hmac(lower(trim(p_value)), fn_encryption_key() || ':pii', 'sha256'), 'hex');
	$FN$ LANGUAGE sql STABLE;

	CREATE OR REPLACE FUNCTION fn_pii_encrypt(p_value TEXT) RETURNS BYTEA AS $FN$
		SELECT CASE WHEN p_value IS NULL OR p_value = '' THEN NULL
		            ELSE pgp_sym_encrypt(p_value, fn_encryption_key(), 'compress-algo=2, cipher-algo=aes256') END;
	$FN$ LANGUAGE sql STABLE;

	CREATE OR REPLACE FUNCTION fn_pii_decrypt(p_blob BYTEA) RETURNS TEXT AS $FN$
		SELECT CASE WHEN p_blob IS NULL THEN NULL ELSE pgp_sym_decrypt(p_blob, fn_encryption_key()) END;
	$FN$ LANGUAGE sql STABLE;

	CREATE TABLE IF NOT EXISTS users (
		id UUID PRIMARY KEY,
		cedula_enc BYTEA NOT NULL,
		cedula_hash VARCHAR(64) UNIQUE NOT NULL,
		phone_enc BYTEA NOT NULL,
		phone_hash VARCHAR(64) UNIQUE NOT NULL,
		phone_verified BOOLEAN DEFAULT false,
		email_enc BYTEA,
		email_hash VARCHAR(64),
		email_verified BOOLEAN DEFAULT false,
		first_name VARCHAR(100) NOT NULL,
		last_name VARCHAR(100) NOT NULL,
		birth_date DATE,
		birth_date_enc BYTEA,
		profile_picture_url TEXT,
		password_hash TEXT NOT NULL,
		biometric_enabled BOOLEAN DEFAULT false,
		kyc_level INT DEFAULT 0,
		kyc_status VARCHAR(20) DEFAULT 'pending',
		kyc_verified_at TIMESTAMPTZ,
		role VARCHAR(20) NOT NULL DEFAULT 'user',
		-- Plan de facturacion (migracion 048). Faltaba aqui: user.GetPlan lo
		-- consulta y contra este esquema habria fallado. Este archivo declara la
		-- tabla A MANO y no lee migrations/, asi que cada columna nueva hay que
		-- ponerla en los dos lugares.
		plan VARCHAR(10) NOT NULL DEFAULT 'free',
		-- Nombre de usuario y entrada sin contrasena (migracion 058).
		username VARCHAR(20),
		demo_login BOOLEAN NOT NULL DEFAULT false,
		status VARCHAR(20) DEFAULT 'active',
		blocked_at TIMESTAMPTZ,
		blocked_reason TEXT,
		blocked_by UUID REFERENCES users(id) ON DELETE SET NULL,
		expires_at TIMESTAMPTZ,
		-- Referral program (migration 051). Production has NO default (the app
		-- generates the code); the DEFAULT here only keeps the bare
		-- INSERT INTO users of older tests working. Hex upper still satisfies
		-- the format CHECK.
		referral_code VARCHAR(8) NOT NULL DEFAULT upper(substr(md5(random()::text), 1, 8)),
		referred_by UUID REFERENCES users(id) ON DELETE SET NULL,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW(),
		last_login_at TIMESTAMPTZ,
		deleted_at TIMESTAMPTZ,
		CONSTRAINT chk_users_referral_code CHECK (referral_code ~ '^[A-Z0-9]{8}$'),
		CONSTRAINT chk_users_not_self_referred CHECK (referred_by IS NULL OR referred_by <> id),
		CONSTRAINT chk_users_plan CHECK (plan IN ('free', 'plus', 'pro')),
		CONSTRAINT chk_users_username_formato CHECK (username IS NULL OR username ~ '^[a-z][a-z0-9._-]{2,19}$'),
		CONSTRAINT chk_users_demo_login_no_admin CHECK (NOT (demo_login AND role = 'admin') OR COALESCE(username, '') = 'keilor')
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uq_users_username ON users (username) WHERE username IS NOT NULL;
	-- A persisted local test DB predates the columns above (CREATE TABLE IF NOT
	-- EXISTS is a no-op there); CI always starts from an empty database.
	ALTER TABLE users ADD COLUMN IF NOT EXISTS referral_code VARCHAR(8) NOT NULL DEFAULT upper(substr(md5(random()::text), 1, 8));
	ALTER TABLE users ADD COLUMN IF NOT EXISTS plan VARCHAR(10) NOT NULL DEFAULT 'free';
	ALTER TABLE users ADD COLUMN IF NOT EXISTS username VARCHAR(20);
	ALTER TABLE users ADD COLUMN IF NOT EXISTS demo_login BOOLEAN NOT NULL DEFAULT false;
	-- El CHECK de la 084: ningun administrador entra sin contrasena, salvo
	-- keilor. Se rehace en cada arranque porque la prueba de la bajada de la 084
	-- lo deja como el de la 058, y una base persistida trae el viejo.
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_demo_login_no_admin;
	ALTER TABLE users ADD CONSTRAINT chk_users_demo_login_no_admin
		CHECK (NOT (demo_login AND role = 'admin') OR COALESCE(username, '') = 'keilor');
	-- Migracion 093: la cuenta con la que revisan las tiendas. La marca se fija al
	-- crear la fila y no cambia.
	ALTER TABLE users ADD COLUMN IF NOT EXISTS cuenta_revision BOOLEAN NOT NULL DEFAULT false;
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_cuenta_revision;
	ALTER TABLE users ADD CONSTRAINT chk_users_cuenta_revision
		CHECK (NOT cuenta_revision OR (role = 'user' AND NOT demo_login));
	CREATE OR REPLACE FUNCTION fn_users_cuenta_revision_fija() RETURNS TRIGGER AS $FN$
	BEGIN
		IF NEW.cuenta_revision IS DISTINCT FROM OLD.cuenta_revision THEN
			RAISE EXCEPTION 'users.cuenta_revision se fija al crear la cuenta y no cambia'
				USING ERRCODE = 'restrict_violation';
		END IF;
		RETURN NEW;
	END;
	$FN$ LANGUAGE plpgsql;
	DROP TRIGGER IF EXISTS trg_users_cuenta_revision_fija ON users;
	CREATE TRIGGER trg_users_cuenta_revision_fija
		BEFORE UPDATE OF cuenta_revision ON users
		FOR EACH ROW EXECUTE FUNCTION fn_users_cuenta_revision_fija();
	-- Igual que la 074: el idioma de la cuenta, con el que se escriben sus avisos.
	-- NULL es "no eligio" (los avisos salen en espanol). Los dos ALTER COLUMN
	-- dejan igual una base de pruebas creada con la version anterior.
	ALTER TABLE users ADD COLUMN IF NOT EXISTS language VARCHAR(5);
	ALTER TABLE users ALTER COLUMN language DROP NOT NULL;
	ALTER TABLE users ALTER COLUMN language DROP DEFAULT;
	DO $$ BEGIN
		ALTER TABLE users ADD CONSTRAINT chk_users_language CHECK (language IN ('es', 'en', 'fr', 'pt', 'zh-cn', 'ja', 'hi'));
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS referred_by UUID REFERENCES users(id) ON DELETE SET NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS uq_users_referral_code ON users (referral_code);

	-- virtual_cards: migracion 009. La 063 reemplaza las tarjetas VISA viejas y
	-- se prueba ejecutando su propio archivo contra esta tabla.
	CREATE TABLE IF NOT EXISTS virtual_cards (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		card_number VARCHAR(20) NOT NULL,
		last4 VARCHAR(4) NOT NULL,
		expiry_month INTEGER NOT NULL,
		expiry_year INTEGER NOT NULL,
		cardholder_name VARCHAR(200) NOT NULL,
		brand VARCHAR(20) DEFAULT 'visa',
		type VARCHAR(20) DEFAULT 'virtual',
		currency VARCHAR(10) DEFAULT 'CRC',
		status VARCHAR(20) DEFAULT 'active',
		daily_limit BIGINT DEFAULT 50000000,
		monthly_limit BIGINT DEFAULT 200000000,
		atm_limit BIGINT DEFAULT 10000000,
		daily_spent BIGINT DEFAULT 0,
		monthly_spent BIGINT DEFAULT 0,
		provider_card_id VARCHAR(100),
		created_at TIMESTAMP DEFAULT NOW(),
		frozen_at TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_users_referred_by ON users (referred_by) WHERE referred_by IS NOT NULL;
	-- Same fallback for the two CHECKs: ADD COLUMN never adds constraints and
	-- Postgres has no ADD CONSTRAINT IF NOT EXISTS, so a duplicate is swallowed.
	DO $$ BEGIN
		ALTER TABLE users ADD CONSTRAINT chk_users_referral_code CHECK (referral_code ~ '^[A-Z0-9]{8}$');
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;
	DO $$ BEGIN
		ALTER TABLE users ADD CONSTRAINT chk_users_not_self_referred CHECK (referred_by IS NULL OR referred_by <> id);
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;
	-- Account blocking trail (migration 052) and the status CHECK (018) it
	-- relies on; same persisted-DB fallback as the referral columns above.
	ALTER TABLE users ADD COLUMN IF NOT EXISTS blocked_at     TIMESTAMPTZ;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS blocked_reason TEXT;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS blocked_by     UUID REFERENCES users(id) ON DELETE SET NULL;
	CREATE INDEX IF NOT EXISTS idx_users_blocked ON users (blocked_at DESC) WHERE status = 'blocked';
	-- El CHECK de estado es el de la 077, que agrega 'pending_deletion' (la
	-- cuenta con la eliminacion en curso) a los de la 018.
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_status;
	ALTER TABLE users ADD CONSTRAINT chk_users_status
		CHECK (status IN ('active','suspended','blocked','closed','pending_deletion'));
	-- Espejo de los CHECK de la 052: sin ellos una escritura incoherente
	-- (blocked sin fecha ni motivo) pasaria verde en tests y fallaria en prod.
	DO $$ BEGIN
		ALTER TABLE users ADD CONSTRAINT chk_users_blocked_reason_len
			CHECK (blocked_reason IS NULL OR char_length(blocked_reason) <= 500);
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;
	DO $$ BEGIN
		ALTER TABLE users ADD CONSTRAINT chk_users_blocked_coherente CHECK (
			(status = 'blocked' AND blocked_at IS NOT NULL AND blocked_reason IS NOT NULL)
			OR (status <> 'blocked' AND blocked_at IS NULL));
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;
	-- Vencimiento programado (columna en la 053, indice en la 054): mismo
	-- predicado parcial que usa el barrido, para que el plan del test sea el de
	-- produccion. Aqui va sin CONCURRENTLY porque el esquema de pruebas se crea
	-- en una sola consulta, que es de por si una transaccion.
	ALTER TABLE users ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
	-- Eliminacion de cuenta (migracion 077): la solicitud, el plazo, la
	-- conservacion y sus CHECK, iguales que alla. El CHECK de bloqueo se relaja
	-- para 'closed'.
	ALTER TABLE users ADD COLUMN IF NOT EXISTS biometric_public_key TEXT;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_requested_at      TIMESTAMPTZ;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_due_at            TIMESTAMPTZ;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_terms_accepted_at TIMESTAMPTZ;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_channel           VARCHAR(16);
	ALTER TABLE users ADD COLUMN IF NOT EXISTS retention_until            TIMESTAMPTZ;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS retention_extended_at      TIMESTAMPTZ;
	ALTER TABLE users ADD COLUMN IF NOT EXISTS dissociated_at             TIMESTAMPTZ;
	-- Una base de pruebas que sobrevivio a la version anterior de la 077.
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_anonimizada_coherente;
	ALTER TABLE users DROP COLUMN IF EXISTS anonymized_at;
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_deletion_channel;
	ALTER TABLE users ADD CONSTRAINT chk_users_deletion_channel
		CHECK (deletion_channel IS NULL OR deletion_channel IN ('in_app', 'web', 'admin'));
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_solicitud_completa;
	ALTER TABLE users ADD CONSTRAINT chk_users_solicitud_completa CHECK (
		(deletion_requested_at IS NULL AND deletion_due_at IS NULL
		 AND deletion_terms_accepted_at IS NULL AND deletion_channel IS NULL)
		OR (deletion_requested_at IS NOT NULL AND deletion_due_at > deletion_requested_at
		    AND deletion_terms_accepted_at IS NOT NULL AND deletion_channel IS NOT NULL));
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_por_eliminar_coherente;
	ALTER TABLE users ADD CONSTRAINT chk_users_por_eliminar_coherente CHECK (
		(status = 'pending_deletion' AND deletion_requested_at IS NOT NULL AND deleted_at IS NULL)
		OR (status <> 'pending_deletion'
		    AND (deletion_requested_at IS NULL OR status IN ('blocked', 'suspended', 'closed'))));
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_conservacion_coherente;
	ALTER TABLE users ADD CONSTRAINT chk_users_conservacion_coherente CHECK (
		(retention_until IS NULL AND dissociated_at IS NULL)
		OR (retention_until IS NOT NULL AND status = 'closed' AND deleted_at IS NOT NULL
		    AND deletion_requested_at IS NOT NULL));
	CREATE INDEX IF NOT EXISTS idx_users_por_eliminar ON users (deletion_due_at)
		WHERE deletion_requested_at IS NOT NULL AND deleted_at IS NULL;
	CREATE INDEX IF NOT EXISTS idx_users_por_desasociar ON users (retention_until)
		WHERE retention_until IS NOT NULL AND dissociated_at IS NULL;
	ALTER TABLE users DROP CONSTRAINT IF EXISTS chk_users_blocked_coherente;
	ALTER TABLE users ADD CONSTRAINT chk_users_blocked_coherente CHECK (
		(status = 'blocked' AND blocked_at IS NOT NULL AND blocked_reason IS NOT NULL)
		OR status = 'closed'
		OR (status NOT IN ('blocked', 'closed') AND blocked_at IS NULL));
	CREATE INDEX IF NOT EXISTS idx_users_expires_at ON users (expires_at)
		WHERE expires_at IS NOT NULL AND status <> 'blocked' AND deleted_at IS NULL;

	CREATE TABLE IF NOT EXISTS wallets (
		id UUID PRIMARY KEY,
		user_id UUID UNIQUE NOT NULL REFERENCES users(id),
		balance_crc BIGINT DEFAULT 250000000,
		balance_usd BIGINT DEFAULT 50000,
		daily_limit BIGINT DEFAULT 100000000,
		daily_limit_usd BIGINT NOT NULL DEFAULT 19000,
		monthly_limit_usd BIGINT NOT NULL DEFAULT 95000,
		monthly_limit BIGINT DEFAULT 500000000,
		daily_spent BIGINT DEFAULT 0,
		monthly_spent BIGINT DEFAULT 0,
		status VARCHAR(20) DEFAULT 'active',
		version INT DEFAULT 1,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW()
	);
	-- Una base local persistida ya tiene la tabla creada, asi que el CREATE de
	-- arriba es un no-op ahi. Los ALTER van DESPUES de su propio CREATE: puestos
	-- junto a los de users fallaban con "relation wallets does not exist",
	-- porque esa tabla se crea mas abajo.
	ALTER TABLE wallets ADD COLUMN IF NOT EXISTS daily_limit_usd BIGINT NOT NULL DEFAULT 19000;
	ALTER TABLE wallets ADD COLUMN IF NOT EXISTS monthly_limit_usd BIGINT NOT NULL DEFAULT 95000;

	CREATE TABLE IF NOT EXISTS user_sessions (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		access_jti UUID,
		refresh_jti UUID,
		device_fingerprint VARCHAR(128),
		token_hash TEXT,
		refresh_token_hash TEXT,
		ip_address INET,
		user_agent TEXT,
		expires_at TIMESTAMPTZ NOT NULL,
		revoked_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS refresh_tokens (
		jti UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		parent_jti UUID,
		family_id UUID NOT NULL,
		token_hash VARCHAR(128) NOT NULL,
		issued_at TIMESTAMPTZ DEFAULT NOW(),
		expires_at TIMESTAMPTZ NOT NULL,
		used_at TIMESTAMPTZ,
		revoked_at TIMESTAMPTZ,
		ip_address INET,
		user_agent TEXT
	);

	CREATE TABLE IF NOT EXISTS password_reset_tokens (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		token_hash VARCHAR(128) NOT NULL UNIQUE,
		requested_ip INET,
		expires_at TIMESTAMPTZ NOT NULL,
		used_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS mfa_challenges (
		id UUID PRIMARY KEY,
		user_id UUID NOT NULL REFERENCES users(id),
		purpose VARCHAR(32) NOT NULL,
		code_hash VARCHAR(128) NOT NULL,
		metadata JSONB DEFAULT '{}',
		attempts INT DEFAULT 0,
		max_attempts INT DEFAULT 3,
		verified_at TIMESTAMPTZ,
		consumed_at TIMESTAMPTZ,
		expires_at TIMESTAMPTZ NOT NULL,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS user_totp (
		user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
		secret_enc BYTEA NOT NULL,
		enabled BOOLEAN NOT NULL DEFAULT FALSE,
		last_used_step BIGINT NOT NULL DEFAULT 0,
		failed_attempts INT NOT NULL DEFAULT 0,
		locked_until TIMESTAMPTZ,
		confirmed_at TIMESTAMPTZ,
		disabled_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS totp_recovery_codes (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		code_hash VARCHAR(64) NOT NULL,
		used_at TIMESTAMPTZ,
		invalidated_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	-- Espejo de la 055 para bases de test ya persistidas.
	ALTER TABLE user_totp ADD COLUMN IF NOT EXISTS disabled_at TIMESTAMPTZ;
	ALTER TABLE totp_recovery_codes ADD COLUMN IF NOT EXISTS invalidated_at TIMESTAMPTZ;

	CREATE TABLE IF NOT EXISTS transactions (
		id UUID PRIMARY KEY,
		wallet_id UUID NOT NULL,
		user_id UUID NOT NULL,
		type VARCHAR(30) NOT NULL,
		amount BIGINT NOT NULL,
		currency VARCHAR(3) DEFAULT 'CRC',
		fee BIGINT DEFAULT 0,
		counterparty_type VARCHAR(30),
		counterparty_id UUID,
		-- Must match migration 001 exactly: this column was VARCHAR(200) here
		-- while production is VARCHAR(100), so an over-long name passed the
		-- tests and only failed in production.
		counterparty_name VARCHAR(100),
		-- Igual que la 001: VARCHAR(15). SINPE guarda aqui el telefono de
		-- destino, y con 20 una forma mas larga pasaria las pruebas.
		counterparty_phone VARCHAR(15),
		status VARCHAR(20) DEFAULT 'pending',
		external_reference VARCHAR(100),
		metadata JSONB DEFAULT '{}',
		idempotency_key VARCHAR(120),
		created_at TIMESTAMPTZ DEFAULT NOW(),
		processed_at TIMESTAMPTZ,
		completed_at TIMESTAMPTZ,
		created_date DATE DEFAULT CURRENT_DATE,
		-- Como uq_tx_user_idempotency (018): la llave es unica por dia, no para
		-- siempre. Con (user_id, idempotency_key) las pruebas no veian lo que
		-- pasa en produccion cuando una llave vuelve otro dia.
		UNIQUE (user_id, idempotency_key, created_date)
	);
	-- En una base local persistida el CREATE de arriba es un no-op y la tabla
	-- conserva la llave unica para siempre: las pruebas de la fila de otro dia
	-- chocaban (23505) sin que el codigo estuviera mal.
	DO $$
	BEGIN
		IF EXISTS (SELECT 1 FROM pg_constraint
		            WHERE conname = 'transactions_user_id_idempotency_key_key') THEN
			ALTER TABLE transactions DROP CONSTRAINT transactions_user_id_idempotency_key_key;
		END IF;
		IF NOT EXISTS (SELECT 1 FROM pg_constraint
		                WHERE conname = 'transactions_user_id_idempotency_key_created_date_key') THEN
			ALTER TABLE transactions ADD CONSTRAINT transactions_user_id_idempotency_key_created_date_key
				UNIQUE (user_id, idempotency_key, created_date);
		END IF;
	END $$;

	-- ── Ledger ──────────────────────────────────────────────────────────
	CREATE TABLE IF NOT EXISTS ledger_accounts (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		code VARCHAR(64) NOT NULL UNIQUE,
		type VARCHAR(32) NOT NULL,
		user_id UUID,
		-- Mirrors migration 045: accounts owned by a shop, so business income is
		-- kept apart from the owner's personal wallet.
		merchant_id UUID,
		currency VARCHAR(3) NOT NULL,
		normal_balance VARCHAR(8) NOT NULL,
		metadata JSONB DEFAULT '{}',
		created_at TIMESTAMPTZ DEFAULT NOW()
	);
	-- Migracion 077: la cuenta de quien pidio cerrarla deja de resolverse.
	ALTER TABLE ledger_accounts ADD COLUMN IF NOT EXISTS closed_at TIMESTAMPTZ;
	CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_user_currency
		ON ledger_accounts (user_id, currency) WHERE type = 'user_wallet';
	CREATE UNIQUE INDEX IF NOT EXISTS idx_ledger_accounts_merchant_ccy
		ON ledger_accounts (merchant_id, currency) WHERE merchant_id IS NOT NULL;

	INSERT INTO ledger_accounts (code, type, currency, normal_balance) VALUES
		('SYSTEM:FEES:CRC',      'system_fee', 'CRC', 'credit'),
		('SYSTEM:FEES:USD',      'system_fee', 'USD', 'credit'),
		('SYSTEM:SUSPENSE:CRC',  'suspense',   'CRC', 'credit'),
		('SYSTEM:SUSPENSE:USD',  'suspense',   'USD', 'credit'),
		('SYSTEM:EXTERNAL:CRC',  'external',   'CRC', 'credit'),
		('SYSTEM:EXTERNAL:USD',  'external',   'USD', 'credit'),
		('SYSTEM:RESERVE:CRC',   'reserve',    'CRC', 'debit'),
		('SYSTEM:RESERVE:USD',   'reserve',    'USD', 'debit'),
		('SYSTEM:ESCROW:CRC',    'escrow',     'CRC', 'credit'),
		('SYSTEM:ESCROW:USD',    'escrow',     'USD', 'credit'),
		('SYSTEM:EXTERNAL:MOCK:CRC', 'external', 'CRC', 'credit'),
		('SYSTEM:EXTERNAL:MOCK:USD', 'external', 'USD', 'credit'),
		('SYSTEM:SAVINGS:CRC', 'savings', 'CRC', 'credit'),
		('SYSTEM:SAVINGS:USD', 'savings', 'USD', 'credit'),
		('SYSTEM:PROMOTIONS:CRC', 'promotions', 'CRC', 'credit'),
		('SYSTEM:CAPITAL:CRC', 'capital', 'CRC', 'debit'),
		('SYSTEM:CAPITAL:USD', 'capital', 'USD', 'debit'),
		('SYSTEM:REVIEW:CRC', 'suspense', 'CRC', 'credit'),
		('SYSTEM:REVIEW:USD', 'suspense', 'USD', 'credit')
	ON CONFLICT (code) DO NOTHING;

	CREATE TABLE IF NOT EXISTS api_keys (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name VARCHAR(100) NOT NULL,
		prefix VARCHAR(16) NOT NULL,
		key_hash VARCHAR(64) NOT NULL UNIQUE,
		scopes TEXT NOT NULL DEFAULT 'escrow:read,escrow:write',
		status VARCHAR(16) NOT NULL DEFAULT 'active' CHECK (status IN ('active','revoked')),
		last_used_at TIMESTAMP,
		created_at TIMESTAMP NOT NULL DEFAULT NOW(),
		revoked_at TIMESTAMP,
		expires_at TIMESTAMPTZ
	);

	CREATE TABLE IF NOT EXISTS push_subscriptions (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id),
		endpoint TEXT NOT NULL UNIQUE,
		auth_key TEXT NOT NULL,
		p256dh_key TEXT NOT NULL,
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS push_dispositivos (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id),
		token TEXT NOT NULL UNIQUE,
		plataforma VARCHAR(16) NOT NULL CHECK (plataforma IN ('android')),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	-- Espeja las migraciones 013, 073 y 092.
	CREATE TABLE IF NOT EXISTS notification_history (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id),
		title VARCHAR(200) NOT NULL,
		body TEXT NOT NULL,
		type VARCHAR(50),
		read_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT NOW()
	);
	ALTER TABLE notification_history ADD COLUMN IF NOT EXISTS hidden_at TIMESTAMPTZ;
	ALTER TABLE notification_history ADD COLUMN IF NOT EXISTS datos JSONB;

	CREATE TABLE IF NOT EXISTS webhook_endpoints (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		url TEXT NOT NULL,
		secret TEXT NOT NULL,
		events TEXT NOT NULL DEFAULT '*',
		status VARCHAR(16) NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
		created_at TIMESTAMP NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS webhook_deliveries (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		endpoint_id UUID NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
		event_type VARCHAR(64) NOT NULL,
		payload JSONB NOT NULL,
		status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','delivered','failed')),
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at TIMESTAMP NOT NULL DEFAULT NOW(),
		response_code INTEGER,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL DEFAULT NOW(),
		delivered_at TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS escrow_agreements (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		buyer_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
		seller_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
		amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
		currency VARCHAR(3) NOT NULL DEFAULT 'CRC' CHECK (currency IN ('CRC','USD')),
		status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN
			('pending','funded','released','refunded','disputed','cancelled')),
		description TEXT NOT NULL,
		dispute_reason TEXT,
		funded_at TIMESTAMP,
		released_at TIMESTAMP,
		refunded_at TIMESTAMP,
		disputed_at TIMESTAMP,
		cancelled_at TIMESTAMP,
		created_at TIMESTAMP NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMP NOT NULL DEFAULT NOW(),
		settled_at TIMESTAMPTZ,
		-- migracion 064: plazos de entrega y de revision
		delivered_at TIMESTAMPTZ,
		entregar_antes TIMESTAMPTZ,
		revisar_antes TIMESTAMPTZ,
		aviso_vencimiento_at TIMESTAMPTZ,
		cerrado_por_vencimiento VARCHAR(16)
			CHECK (cerrado_por_vencimiento IS NULL OR cerrado_por_vencimiento IN ('entrega','revision')),
		CHECK (buyer_id <> seller_id)
	);

	CREATE TABLE IF NOT EXISTS payouts (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
		rail VARCHAR(32) NOT NULL,
		amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
		currency VARCHAR(3) NOT NULL DEFAULT 'CRC' CHECK (currency IN ('CRC','USD')),
		status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN
			('pending','processing','completed','failed')),
		destination JSONB NOT NULL,
		external_id TEXT,
		failure_reason TEXT,
		idempotency_key TEXT NOT NULL,
		processing_at TIMESTAMP,
		completed_at TIMESTAMP,
		failed_at TIMESTAMP,
		created_at TIMESTAMP NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMP NOT NULL DEFAULT NOW(),
		CONSTRAINT uq_payout_idempotency UNIQUE (user_id, idempotency_key)
	);

	CREATE TABLE IF NOT EXISTS journal_postings (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		tx_id UUID,
		posted_at TIMESTAMPTZ DEFAULT NOW(),
		description TEXT NOT NULL,
		metadata JSONB DEFAULT '{}',
		idempotency_key VARCHAR(160) UNIQUE,
		created_by UUID
	);

	CREATE TABLE IF NOT EXISTS journal_entries (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		posting_id UUID NOT NULL REFERENCES journal_postings(id),
		account_id UUID NOT NULL REFERENCES ledger_accounts(id),
		direction VARCHAR(8) NOT NULL,
		amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
		currency VARCHAR(3) NOT NULL,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);

	CREATE OR REPLACE FUNCTION fn_journal_posting_balanced()
	RETURNS TRIGGER AS $$
	DECLARE
		unbalanced RECORD;
	BEGIN
		FOR unbalanced IN
			SELECT je.currency,
			       SUM(CASE WHEN je.direction='debit' THEN je.amount_minor ELSE 0 END) AS dr,
			       SUM(CASE WHEN je.direction='credit' THEN je.amount_minor ELSE 0 END) AS cr
			FROM journal_entries je
			WHERE je.posting_id = NEW.posting_id
			GROUP BY je.currency
			HAVING SUM(CASE WHEN je.direction='debit' THEN je.amount_minor ELSE 0 END)
				 <> SUM(CASE WHEN je.direction='credit' THEN je.amount_minor ELSE 0 END)
		LOOP
			RAISE EXCEPTION 'unbalanced posting %', NEW.posting_id;
		END LOOP;
		RETURN NULL;
	END;
	$$ LANGUAGE plpgsql;

	DROP TRIGGER IF EXISTS trg_journal_entries_balance ON journal_entries;
	CREATE CONSTRAINT TRIGGER trg_journal_entries_balance
		AFTER INSERT ON journal_entries
		DEFERRABLE INITIALLY DEFERRED
		FOR EACH ROW EXECUTE FUNCTION fn_journal_posting_balanced();

	-- Append-only enforcement — mirrors migration 020 so integration tests
	-- exercise the immutability guarantee, not just the balance trigger.
	CREATE OR REPLACE FUNCTION fn_journal_immutable()
	RETURNS TRIGGER AS $$
	BEGIN
		RAISE EXCEPTION 'journal entries are append-only (op=%, tbl=%)',
			TG_OP, TG_TABLE_NAME USING ERRCODE = 'restrict_violation';
	END;
	$$ LANGUAGE plpgsql;

	-- exchange_rates: migraciones 011 + 019 + 021, en la forma que tiene hoy la
	-- base. Es una tabla HISTORIZADA: una sola fila vigente por par
	-- (effective_to IS NULL, indice unico parcial) y un disparador que cierra
	-- la vigente al insertar una nueva. Sin ella aca, la actualizacion del
	-- tipo de cambio no tenia contra que probarse — y su ON CONFLICT roto
	-- (la restriccion que nombraba dejo de existir en la 021) nunca se vio.
	CREATE TABLE IF NOT EXISTS exchange_rates (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		from_currency VARCHAR(10) NOT NULL,
		to_currency VARCHAR(10) NOT NULL,
		rate NUMERIC(20, 10) NOT NULL CHECK (rate > 0),
		source VARCHAR(30) DEFAULT 'manual',
		updated_at TIMESTAMP DEFAULT NOW(),
		effective_from TIMESTAMP NOT NULL DEFAULT NOW(),
		effective_to TIMESTAMP,
		spread_bps INTEGER NOT NULL DEFAULT 0 CHECK (spread_bps BETWEEN 0 AND 1000),
		source_rate NUMERIC(20, 10),
		CONSTRAINT chk_fx_period_valid CHECK (effective_to IS NULL OR effective_to > effective_from)
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uq_fx_active_pair
		ON exchange_rates (from_currency, to_currency) WHERE effective_to IS NULL;

	CREATE OR REPLACE FUNCTION fn_fx_close_active()
	RETURNS TRIGGER AS $$
	BEGIN
		IF NEW.effective_to IS NULL THEN
			UPDATE exchange_rates
				SET effective_to = NEW.effective_from
			WHERE from_currency = NEW.from_currency
			  AND to_currency   = NEW.to_currency
			  AND effective_to IS NULL
			  AND id <> NEW.id;
		END IF;
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql;

	DROP TRIGGER IF EXISTS trg_fx_close_active ON exchange_rates;
	CREATE TRIGGER trg_fx_close_active
		BEFORE INSERT ON exchange_rates
		FOR EACH ROW EXECUTE FUNCTION fn_fx_close_active();

	DROP TRIGGER IF EXISTS trg_journal_entries_immutable ON journal_entries;
	CREATE TRIGGER trg_journal_entries_immutable
		BEFORE UPDATE OR DELETE ON journal_entries
		FOR EACH ROW EXECUTE FUNCTION fn_journal_immutable();

	DROP TRIGGER IF EXISTS trg_journal_postings_immutable ON journal_postings;
	CREATE TRIGGER trg_journal_postings_immutable
		BEFORE UPDATE OR DELETE ON journal_postings
		FOR EACH ROW EXECUTE FUNCTION fn_journal_immutable();

	CREATE OR REPLACE VIEW ledger_account_balances AS
	SELECT la.id AS account_id, la.code, la.type, la.user_id, la.currency, la.normal_balance,
		COALESCE(SUM(CASE WHEN je.direction='debit' THEN je.amount_minor ELSE 0 END), 0) AS total_debit,
		COALESCE(SUM(CASE WHEN je.direction='credit' THEN je.amount_minor ELSE 0 END), 0) AS total_credit,
		CASE la.normal_balance
			WHEN 'debit'  THEN COALESCE(SUM(CASE WHEN je.direction='debit'  THEN je.amount_minor ELSE -je.amount_minor END), 0)
			WHEN 'credit' THEN COALESCE(SUM(CASE WHEN je.direction='credit' THEN je.amount_minor ELSE -je.amount_minor END), 0)
		END AS balance_minor
	FROM ledger_accounts la
	LEFT JOIN journal_entries je ON je.account_id = la.id
	GROUP BY la.id, la.code, la.type, la.user_id, la.currency, la.normal_balance;

	CREATE OR REPLACE VIEW wallet_journal_drift AS
	SELECT w.user_id,
		w.balance_crc AS cache_crc,
		COALESCE(crc.balance_minor, 0) AS journal_crc,
		(w.balance_crc - COALESCE(crc.balance_minor, 0)) AS drift_crc,
		w.balance_usd AS cache_usd,
		COALESCE(usd.balance_minor, 0) AS journal_usd,
		(w.balance_usd - COALESCE(usd.balance_minor, 0)) AS drift_usd
	FROM wallets w
	LEFT JOIN ledger_account_balances crc ON crc.user_id = w.user_id AND crc.currency='CRC'
	LEFT JOIN ledger_account_balances usd ON usd.user_id = w.user_id AND usd.currency='USD';

	-- Other domains (kept minimal for cross-package tests)
	CREATE TABLE IF NOT EXISTS sinpe_contacts (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id),
		phone VARCHAR(20) NOT NULL,
		name VARCHAR(200) NOT NULL,
		bank VARCHAR(100),
		is_favorite BOOLEAN DEFAULT false,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		UNIQUE(user_id, phone)
	);

	-- Los anchos y los controles de produccion (migracion 023). Con columnas
	-- mas holgadas, las pruebas no veian el nombre que en produccion no entra:
	-- desde que el historial se escribe dentro de la transaccion del dinero,
	-- ese INSERT fallido es un envio que no sale.
	CREATE TABLE IF NOT EXISTS sinpe_history (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL,
		phone VARCHAR(15) NOT NULL,
		contact_name VARCHAR(100) NOT NULL,
		amount BIGINT NOT NULL,
		fee BIGINT DEFAULT 0,
		type VARCHAR(20) NOT NULL,
		status VARCHAR(20) DEFAULT 'completed',
		description TEXT,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		CONSTRAINT chk_sinpe_amount_positive CHECK (amount > 0),
		CONSTRAINT chk_sinpe_type CHECK (type IN ('sent','received'))
	);

	-- Crypto (NUMERIC precision per migration 019).
	CREATE TABLE IF NOT EXISTS crypto_assets (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL,
		symbol VARCHAR(20) NOT NULL,
		name VARCHAR(100) NOT NULL,
		balance NUMERIC(38,18) DEFAULT 0,
		avg_cost NUMERIC(38,18) DEFAULT 0,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW(),
		UNIQUE(user_id, symbol)
	);
	-- Espejo del CHECK de la 019. Sin el, descontar un activo por el INSERT ...
	-- ON CONFLICT con delta negativo pasaba verde aqui y fallaba SIEMPRE en
	-- produccion: Postgres evalua el CHECK sobre la fila que propone el INSERT,
	-- antes de resolver el conflicto. Vender cripto murio asi.
	DO $$ BEGIN
		ALTER TABLE crypto_assets ADD CONSTRAINT chk_crypto_balance_nonneg CHECK (balance >= 0);
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;

	CREATE TABLE IF NOT EXISTS crypto_transactions (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL,
		type VARCHAR(20) NOT NULL,
		asset VARCHAR(40) NOT NULL,
		amount NUMERIC(38,18) NOT NULL,
		price NUMERIC(38,18) DEFAULT 0,
		total NUMERIC(38,18) DEFAULT 0,
		currency VARCHAR(10) NOT NULL,
		fee NUMERIC(38,18) DEFAULT 0,
		status VARCHAR(20) DEFAULT 'completed',
		created_at TIMESTAMPTZ DEFAULT NOW(),
		-- Las tres columnas de la 072, que usa TODA insercion y TODA lectura de
		-- esta tabla (insertarMovimiento y columnasDeMovimiento las nombran
		-- siempre, no solo al enviar). Sin ellas aqui, comprar y vender fallan
		-- en las pruebas por una columna que si existe en produccion.
		counterparty_user_id UUID,
		counterparty_name VARCHAR(160),
		idempotency_key VARCHAR(140)
	);
	-- El indice unico parcial de la 072: es lo que hace que un reintento del
	-- mismo envio no envie dos veces. La idempotencia del envio se prueba
	-- mandando la misma llave dos veces, asi que sin este indice la prueba
	-- pasaria en verde contra un esquema que no frena nada.
	CREATE UNIQUE INDEX IF NOT EXISTS uq_crypto_tx_llave
		ON crypto_transactions (user_id, idempotency_key)
		WHERE idempotency_key IS NOT NULL;
	-- Los otros dos CHECK de la 019. La anotacion de compras y ventas corre
	-- dentro de la transaccion del asiento: si choca con uno de estos en
	-- produccion, se cae la operacion entera, asi que aqui tiene que chocar igual.
	DO $$ BEGIN
		ALTER TABLE crypto_transactions ADD CONSTRAINT chk_crypto_tx_amount_positive CHECK (amount > 0);
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;
	DO $$ BEGIN
		ALTER TABLE crypto_transactions ADD CONSTRAINT chk_crypto_tx_type CHECK (
			type IN ('buy','sell','convert','send','receive','stake','unstake','reward'));
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;

	-- La comision que KiramoPay cobra por un envio, en el MISMO activo (072).
	-- Las cuentas de comisiones del libro son de fiat y no pueden guardar BTC.
	CREATE TABLE IF NOT EXISTS crypto_platform_fees (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL,
		crypto_tx_id UUID NOT NULL,
		asset VARCHAR(20) NOT NULL,
		amount NUMERIC(38,18) NOT NULL,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);
	DO $$ BEGIN
		ALTER TABLE crypto_platform_fees ADD CONSTRAINT chk_crypto_fee_positiva CHECK (amount > 0);
	EXCEPTION WHEN duplicate_object THEN NULL; END $$;
	CREATE UNIQUE INDEX IF NOT EXISTS uq_crypto_fee_por_movimiento
		ON crypto_platform_fees (crypto_tx_id);

	CREATE TABLE IF NOT EXISTS crypto_staking (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL,
		asset VARCHAR(20) NOT NULL,
		amount NUMERIC(38,18) NOT NULL,
		apy NUMERIC(8,4) DEFAULT 0,
		start_date TIMESTAMPTZ DEFAULT NOW(),
		locked BOOLEAN DEFAULT false,
		lock_days INT DEFAULT 0,
		earned NUMERIC(38,18) DEFAULT 0,
		status VARCHAR(20) DEFAULT 'active',
		created_at TIMESTAMPTZ DEFAULT NOW()
	);

	-- Alertas de precio (migraciones 004, 019 y 071). La 071 agrega el estado
	-- de cumplida y quitada, y el CHECK que impide que una cumplida siga activa:
	-- el barrido de alertas escribe esas columnas y las pruebas de integracion
	-- lo ejercitan contra este esquema.
	CREATE TABLE IF NOT EXISTS crypto_price_alerts (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL,
		asset VARCHAR(20) NOT NULL,
		target_price NUMERIC(38,18) NOT NULL,
		direction VARCHAR(10) NOT NULL,
		active BOOLEAN DEFAULT true,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		cumplida_at TIMESTAMPTZ,
		precio_cumplida NUMERIC(38,18),
		borrada_at TIMESTAMPTZ,
		CONSTRAINT chk_alert_target_positive CHECK (target_price > 0),
		CONSTRAINT chk_alert_direction CHECK (direction IN ('above','below')),
		CONSTRAINT chk_alert_cumplida CHECK ((cumplida_at IS NULL) = (precio_cumplida IS NULL)
			AND NOT (active AND cumplida_at IS NOT NULL))
	);
	ALTER TABLE crypto_price_alerts ADD COLUMN IF NOT EXISTS cumplida_at TIMESTAMPTZ;
	ALTER TABLE crypto_price_alerts ADD COLUMN IF NOT EXISTS precio_cumplida NUMERIC(38,18);
	ALTER TABLE crypto_price_alerts ADD COLUMN IF NOT EXISTS borrada_at TIMESTAMPTZ;

	-- Dividir cuenta (migration 008). No estaba en el esquema de pruebas, asi
	-- que ninguna prueba ejecutaba su SQL: el 42P08 que impedia crear TODA
	-- division llego a produccion con la CI en verde.
	CREATE TABLE IF NOT EXISTS split_groups (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		creator_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title VARCHAR(200) NOT NULL,
		description TEXT,
		total_amount BIGINT NOT NULL,
		currency VARCHAR(10) DEFAULT 'CRC',
		split_type VARCHAR(20) NOT NULL,
		status VARCHAR(20) DEFAULT 'active',
		created_at TIMESTAMP DEFAULT NOW(),
		settled_at TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS split_shares (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		group_id UUID NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
		user_id UUID REFERENCES users(id) ON DELETE SET NULL,
		user_phone VARCHAR(20),
		user_name VARCHAR(100) NOT NULL,
		amount BIGINT NOT NULL,
		status VARCHAR(20) DEFAULT 'pending',
		paid_at TIMESTAMP
	);

	-- KYC / AML (migration 025).
	CREATE TABLE IF NOT EXISTS kyc_verifications (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id),
		level_requested INTEGER NOT NULL,
		status VARCHAR(20) NOT NULL DEFAULT 'pending',
		full_legal_name VARCHAR(200) NOT NULL,
		birth_date DATE,
		nationality VARCHAR(2),
		document_type VARCHAR(30) NOT NULL,
		document_number VARCHAR(60) NOT NULL,
		screening_result VARCHAR(20) NOT NULL DEFAULT 'pending',
		reviewer_notes TEXT,
		decided_by UUID REFERENCES users(id),
		submitted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		decided_at TIMESTAMPTZ
	);

	CREATE TABLE IF NOT EXISTS kyc_documents (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		verification_id UUID NOT NULL REFERENCES kyc_verifications(id) ON DELETE CASCADE,
		doc_type VARCHAR(30) NOT NULL,
		file_ref TEXT NOT NULL,
		sha256 VARCHAR(64),
		uploaded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT chk_kyc_doc_type CHECK (doc_type IN ('id_front','id_back','proof_of_address','selfie'))
	);

	CREATE TABLE IF NOT EXISTS sanction_list (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		source VARCHAR(20) NOT NULL,
		full_name VARCHAR(200) NOT NULL,
		normalized_name VARCHAR(200) NOT NULL,
		birth_date DATE,
		nationality VARCHAR(2),
		program VARCHAR(100),
		added_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS sanction_screenings (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID REFERENCES users(id),
		verification_id UUID REFERENCES kyc_verifications(id) ON DELETE SET NULL,
		query_name VARCHAR(200) NOT NULL,
		normalized_query VARCHAR(200) NOT NULL,
		result VARCHAR(20) NOT NULL,
		match_count INTEGER NOT NULL DEFAULT 0,
		matched_ids TEXT,
		screened_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS uif_reports (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id),
		tx_id UUID,
		report_type VARCHAR(20) NOT NULL,
		amount_minor BIGINT NOT NULL,
		currency VARCHAR(10) NOT NULL,
		daily_total_minor BIGINT NOT NULL DEFAULT 0,
		reason TEXT NOT NULL,
		status VARCHAR(20) NOT NULL DEFAULT 'pending',
		reviewer_id UUID REFERENCES users(id),
		reviewer_notes TEXT,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		reviewed_at TIMESTAMPTZ,
		-- migracion 065: el acumulado de 30 dias que disparo el caso
		acumulado_30d_minor BIGINT,
		-- migracion 080: el mes calendario del caso y sus dos totales en dolares
		mes DATE,
		salidas_mes_usd_minor BIGINT,
		entradas_mes_usd_minor BIGINT
	);
	-- Una base local persistida ya tiene la tabla y el CREATE no le agrega nada.
	ALTER TABLE uif_reports
		ADD COLUMN IF NOT EXISTS mes DATE,
		ADD COLUMN IF NOT EXISTS salidas_mes_usd_minor BIGINT,
		ADD COLUMN IF NOT EXISTS entradas_mes_usd_minor BIGINT;
	CREATE UNIQUE INDEX IF NOT EXISTS uq_uif_reports_tx_single
		ON uif_reports(tx_id, report_type) WHERE tx_id IS NOT NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS uq_uif_reports_cierre
		ON uif_reports (user_id, mes, report_type) WHERE tx_id IS NULL AND mes IS NOT NULL;

	-- Migracion 080: la venta de referencia de cada dia, el registro de cada
	-- movimiento que evalua la UIF y la marca de los meses cerrados.
	CREATE TABLE IF NOT EXISTS tipo_de_cambio_diario (
		moneda        VARCHAR(10)    NOT NULL,
		fecha         DATE           NOT NULL,
		por_dolar     NUMERIC(20,10) NOT NULL CHECK (por_dolar > 0),
		fuente        VARCHAR(30)    NOT NULL,
		registrado_en TIMESTAMPTZ    NOT NULL DEFAULT NOW(),
		PRIMARY KEY (moneda, fecha)
	);
	CREATE TABLE IF NOT EXISTS uif_movimientos (
		id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id     UUID NOT NULL REFERENCES users(id),
		tx_id       UUID NOT NULL,
		sentido     VARCHAR(10) NOT NULL CHECK (sentido IN ('salida', 'entrada')),
		moneda      VARCHAR(10) NOT NULL,
		monto_minor BIGINT NOT NULL,
		usd_minor   BIGINT,
		tasa        NUMERIC(20,10),
		tasa_fecha  DATE,
		tasa_fuente VARCHAR(30),
		mes         DATE NOT NULL,
		evaluado_en TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT uq_uif_movimientos_tx UNIQUE (tx_id, sentido),
		CONSTRAINT chk_uif_movimientos_tasa CHECK (
			(usd_minor IS NULL AND tasa IS NULL AND tasa_fecha IS NULL AND tasa_fuente IS NULL)
			OR (usd_minor IS NOT NULL AND tasa IS NOT NULL AND tasa_fecha IS NOT NULL AND tasa_fuente IS NOT NULL)
		)
	);
	CREATE INDEX IF NOT EXISTS idx_uif_movimientos_mes ON uif_movimientos (user_id, mes);
	CREATE TABLE IF NOT EXISTS uif_cierres (
		mes        DATE PRIMARY KEY,
		tasas      TEXT NOT NULL,
		clientes   INTEGER NOT NULL,
		casos      INTEGER NOT NULL,
		cerrado_en TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	-- Fraud (migration 010).
	CREATE TABLE IF NOT EXISTS fraud_rules (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		name VARCHAR(200) NOT NULL,
		description TEXT DEFAULT '',
		category VARCHAR(30) NOT NULL,
		condition JSONB NOT NULL,
		score_weight INTEGER NOT NULL,
		active BOOLEAN DEFAULT TRUE,
		created_at TIMESTAMP DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS fraud_assessments (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		tx_type VARCHAR(30) NOT NULL,
		tx_id VARCHAR(100) NOT NULL,
		amount BIGINT NOT NULL,
		risk_score INTEGER NOT NULL,
		risk_level VARCHAR(20) NOT NULL,
		factors TEXT NOT NULL,
		action VARCHAR(20) NOT NULL,
		reviewed_by VARCHAR(100),
		reviewed_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS fraud_alerts (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		assessment_id UUID NOT NULL REFERENCES fraud_assessments(id),
		type VARCHAR(30) NOT NULL,
		severity VARCHAR(20) NOT NULL,
		message TEXT NOT NULL,
		status VARCHAR(20) DEFAULT 'open',
		resolved_by VARCHAR(100),
		resolved_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS user_risk_profiles (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
		overall_risk_score INTEGER DEFAULT 0,
		total_transactions BIGINT DEFAULT 0,
		total_flagged BIGINT DEFAULT 0,
		avg_tx_amount BIGINT DEFAULT 0,
		max_tx_amount BIGINT DEFAULT 0,
		last_activity_at TIMESTAMP DEFAULT NOW(),
		account_age_days INTEGER DEFAULT 0,
		is_restricted BOOLEAN DEFAULT FALSE,
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW()
	);

	INSERT INTO sanction_list (source, full_name, normalized_name, nationality, program)
	SELECT v.source, v.full_name, v.normalized_name, v.nationality, v.program
	FROM (VALUES
		('OFAC', 'Carlos Sancion Prueba',      'carlos sancion prueba',      'CR', 'SDN-TEST'),
		('UN',   'Ivan Testovich Blocklisted', 'ivan testovich blocklisted', 'RU', 'UNSC-TEST')
	) AS v(source, full_name, normalized_name, nationality, program)
	WHERE NOT EXISTS (SELECT 1 FROM sanction_list);

	-- QR merchant payment tables (migrations 007 + 038). FKs use ON DELETE CASCADE
	-- so the truncate-on-each-test cleanup cascades cleanly.
	CREATE TABLE IF NOT EXISTS qr_merchants (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name VARCHAR(200) NOT NULL,
		description TEXT DEFAULT '',
		category VARCHAR(30) NOT NULL,
		logo_url VARCHAR(500),
		qr_code VARCHAR(50) NOT NULL UNIQUE,
		active BOOLEAN DEFAULT TRUE,
		cedula VARCHAR(50) NOT NULL DEFAULT '',
		cedula_type VARCHAR(20) NOT NULL DEFAULT 'fisica',
		legal_name VARCHAR(200) NOT NULL DEFAULT '',
		verification_status VARCHAR(20) NOT NULL DEFAULT 'pending',
		reviewed_at TIMESTAMP,
		reviewed_by UUID REFERENCES users(id),
		rejection_reason TEXT NOT NULL DEFAULT '',
		commission_bps INTEGER NOT NULL DEFAULT 50,
		created_at TIMESTAMP DEFAULT NOW(),
		-- Plan del comercio y promocion de entrada (migracion 068).
		plan VARCHAR(16) NOT NULL DEFAULT 'base',
		promo_hasta TIMESTAMPTZ,
		primera_aprobacion_at TIMESTAMPTZ
	);
	-- Mismo respaldo que users para una base de pruebas persistida: CREATE
	-- TABLE IF NOT EXISTS no agrega columnas a una tabla que ya existia.
	ALTER TABLE qr_merchants ADD COLUMN IF NOT EXISTS plan VARCHAR(16) NOT NULL DEFAULT 'base';
	ALTER TABLE qr_merchants ADD COLUMN IF NOT EXISTS promo_hasta TIMESTAMPTZ;
	ALTER TABLE qr_merchants ADD COLUMN IF NOT EXISTS primera_aprobacion_at TIMESTAMPTZ;
	-- Migracion 077: el comercio de una cuenta cerrada queda cerrado e inactivo.
	ALTER TABLE qr_merchants ADD COLUMN IF NOT EXISTS closed_at TIMESTAMPTZ;
	ALTER TABLE qr_merchants DROP CONSTRAINT IF EXISTS chk_qr_merchants_cerrado_inactivo;
	ALTER TABLE qr_merchants ADD CONSTRAINT chk_qr_merchants_cerrado_inactivo
		CHECK (closed_at IS NULL OR active = false);
	ALTER TABLE qr_merchants DROP CONSTRAINT IF EXISTS chk_qr_merchants_plan;
	ALTER TABLE qr_merchants ADD CONSTRAINT chk_qr_merchants_plan CHECK (plan IN ('base', 'analitica'));
	-- Cierre logico del comercio (migracion 079): la fila se marca, nunca se borra.
	ALTER TABLE qr_merchants ADD COLUMN IF NOT EXISTS closed_by UUID REFERENCES users(id);
	ALTER TABLE qr_merchants ADD COLUMN IF NOT EXISTS closure_reason TEXT;
	ALTER TABLE qr_merchants DROP CONSTRAINT IF EXISTS chk_qr_merchants_cierre;
	ALTER TABLE qr_merchants ADD CONSTRAINT chk_qr_merchants_cierre CHECK (
		(closed_at IS NULL AND closed_by IS NULL AND closure_reason IS NULL)
		OR (closed_at IS NOT NULL AND closed_by IS NOT NULL AND active IS FALSE
			AND closure_reason IS NOT NULL AND btrim(closure_reason) <> '')
	);

	-- Phase 3 of business mode (migration 046): locations, staff, catalog.
	CREATE TABLE IF NOT EXISTS merchant_locations (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		merchant_id UUID NOT NULL REFERENCES qr_merchants(id) ON DELETE CASCADE,
		name VARCHAR(120) NOT NULL,
		address VARCHAR(300) NOT NULL DEFAULT '',
		active BOOLEAN NOT NULL DEFAULT TRUE,
		created_at TIMESTAMP DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS merchant_staff (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		merchant_id UUID NOT NULL REFERENCES qr_merchants(id) ON DELETE CASCADE,
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		role VARCHAR(20) NOT NULL DEFAULT 'cashier',
		status VARCHAR(20) NOT NULL DEFAULT 'active',
		location_id UUID REFERENCES merchant_locations(id) ON DELETE SET NULL,
		added_by UUID NOT NULL REFERENCES users(id),
		created_at TIMESTAMP DEFAULT NOW(),
		revoked_at TIMESTAMP,
		CONSTRAINT chk_merchant_staff_role   CHECK (role IN ('cashier','manager')),
		CONSTRAINT chk_merchant_staff_status CHECK (status IN ('active','revoked')),
		CONSTRAINT uq_merchant_staff_member  UNIQUE (merchant_id, user_id)
	);

	CREATE TABLE IF NOT EXISTS merchant_catalog_items (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		merchant_id UUID NOT NULL REFERENCES qr_merchants(id) ON DELETE CASCADE,
		name VARCHAR(120) NOT NULL,
		price_minor BIGINT NOT NULL,
		currency VARCHAR(10) NOT NULL DEFAULT 'CRC',
		active BOOLEAN NOT NULL DEFAULT TRUE,
		sort_order INTEGER NOT NULL DEFAULT 0,
		created_at TIMESTAMP DEFAULT NOW(),
		deleted_at TIMESTAMPTZ,
		CONSTRAINT chk_catalog_price_positive CHECK (price_minor > 0),
		CONSTRAINT chk_catalog_sacado_inactivo CHECK (deleted_at IS NULL OR active IS FALSE)
	);
	-- Borrado logico del catalogo (migracion 081), con el mismo respaldo que
	-- qr_merchants para una base de pruebas persistida.
	ALTER TABLE merchant_catalog_items ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;
	ALTER TABLE merchant_catalog_items DROP CONSTRAINT IF EXISTS chk_catalog_sacado_inactivo;
	ALTER TABLE merchant_catalog_items ADD CONSTRAINT chk_catalog_sacado_inactivo
		CHECK (deleted_at IS NULL OR active IS FALSE);

	CREATE TABLE IF NOT EXISTS qr_payment_codes (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		creator_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		type VARCHAR(30) NOT NULL,
		amount BIGINT DEFAULT 0,
		currency VARCHAR(10) DEFAULT 'CRC',
		merchant_id UUID REFERENCES qr_merchants(id) ON DELETE CASCADE,
		note TEXT,
		qr_data TEXT NOT NULL UNIQUE,
		single_use BOOLEAN DEFAULT FALSE,
		used BOOLEAN DEFAULT FALSE,
		expires_at TIMESTAMP,
		location_id UUID REFERENCES merchant_locations(id) ON DELETE SET NULL,
		status VARCHAR(20) NOT NULL DEFAULT 'active',
		revoked_at TIMESTAMPTZ,
		created_at TIMESTAMP DEFAULT NOW()
	);

	-- Los dos unicos parciales de la 062: UN codigo vivo por persona-y-moneda y
	-- UNO por comercio-sucursal-y-moneda. El COALESCE es necesario porque en un
	-- indice unico los NULL son distintos entre si.
	CREATE UNIQUE INDEX IF NOT EXISTS ux_qr_code_persona
		ON qr_payment_codes (creator_id, currency)
		WHERE merchant_id IS NULL AND status = 'active';
	CREATE UNIQUE INDEX IF NOT EXISTS ux_qr_code_comercio
		ON qr_payment_codes (merchant_id,
		                     COALESCE(location_id, '00000000-0000-0000-0000-000000000000'::uuid),
		                     currency)
		WHERE merchant_id IS NOT NULL AND status = 'active';

	ALTER TABLE qr_payment_codes DROP CONSTRAINT IF EXISTS chk_qr_code_activo_sin_monto;
	ALTER TABLE qr_payment_codes ADD  CONSTRAINT chk_qr_code_activo_sin_monto CHECK (
		status <> 'active'
		OR (COALESCE(amount,0) = 0 AND COALESCE(single_use,FALSE) = FALSE
		    AND COALESCE(used,FALSE) = FALSE AND expires_at IS NULL)
	);

	CREATE TABLE IF NOT EXISTS qr_charges (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		qr_code_id UUID NOT NULL REFERENCES qr_payment_codes(id),
		merchant_id UUID REFERENCES qr_merchants(id),
		location_id UUID REFERENCES merchant_locations(id) ON DELETE SET NULL,
		created_by UUID NOT NULL REFERENCES users(id),
		amount BIGINT NOT NULL CHECK (amount > 0),
		currency VARCHAR(10) NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		channel VARCHAR(20) NOT NULL DEFAULT 'counter',
		status VARCHAR(20) NOT NULL DEFAULT 'pending',
		qr_data TEXT NOT NULL UNIQUE,
		expires_at TIMESTAMPTZ NOT NULL,
		paid_by UUID REFERENCES users(id),
		paid_tx_id VARCHAR(100),
		paid_at TIMESTAMPTZ,
		superseded_by UUID REFERENCES qr_charges(id),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT chk_qr_charge_status  CHECK (status IN ('pending','paid','cancelled','expired','superseded')),
		CONSTRAINT chk_qr_charge_channel CHECK (channel IN ('counter','link'))
	);
	CREATE INDEX IF NOT EXISTS idx_qr_charges_code_pend
		ON qr_charges (qr_code_id, created_at DESC) WHERE status = 'pending';
	CREATE INDEX IF NOT EXISTS idx_qr_charges_vencidos
		ON qr_charges (expires_at) WHERE status = 'pending';

	-- 090: cobro con Lightning en la billetera propia del comercio.
	ALTER TABLE qr_charges ADD COLUMN IF NOT EXISTS paid_via VARCHAR(20);
	ALTER TABLE qr_charges DROP CONSTRAINT IF EXISTS chk_qr_charge_paid_via;
	ALTER TABLE qr_charges ADD  CONSTRAINT chk_qr_charge_paid_via
		CHECK (paid_via IS NULL OR paid_via = 'lightning');
	CREATE TABLE IF NOT EXISTS merchant_payment_methods (
		merchant_id UUID PRIMARY KEY REFERENCES qr_merchants(id),
		lightning_address VARCHAR(320),
		sinpe_movil VARCHAR(8),
		updated_by UUID NOT NULL REFERENCES users(id),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT chk_mpm_sinpe CHECK (sinpe_movil IS NULL OR sinpe_movil ~ '^[5-8][0-9]{7}$')
	);
	CREATE TABLE IF NOT EXISTS qr_charge_lightning (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		charge_id UUID NOT NULL REFERENCES qr_charges(id),
		merchant_id UUID NOT NULL REFERENCES qr_merchants(id),
		created_by UUID NOT NULL REFERENCES users(id),
		lightning_address VARCHAR(320) NOT NULL,
		invoice TEXT NOT NULL,
		payment_hash CHAR(64) NOT NULL UNIQUE,
		amount_msat BIGINT NOT NULL,
		sats BIGINT NOT NULL CHECK (sats > 0),
		fiat_amount BIGINT NOT NULL CHECK (fiat_amount > 0),
		currency VARCHAR(10) NOT NULL,
		btc_price NUMERIC(24,6) NOT NULL CHECK (btc_price > 0),
		btc_usd NUMERIC(24,6) NOT NULL CHECK (btc_usd > 0),
		usd_rate NUMERIC(18,6),
		verify_url TEXT NOT NULL,
		quote_expires_at TIMESTAMPTZ NOT NULL,
		invoice_expires_at TIMESTAMPTZ NOT NULL,
		status VARCHAR(20) NOT NULL DEFAULT 'pending',
		preimage CHAR(64),
		paid_at TIMESTAMPTZ,
		checked_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT chk_qcl_status CHECK (status IN ('pending','paid','expired')),
		CONSTRAINT chk_qcl_pagada CHECK ((status = 'paid') = (preimage IS NOT NULL AND paid_at IS NOT NULL)),
		CONSTRAINT chk_qcl_msat CHECK (amount_msat = sats * 1000)
	);
	CREATE INDEX IF NOT EXISTS idx_qcl_cobro ON qr_charge_lightning (charge_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_qcl_pendientes ON qr_charge_lightning (invoice_expires_at) WHERE status = 'pending';
	CREATE INDEX IF NOT EXISTS idx_qcl_pagadas ON qr_charge_lightning (merchant_id, paid_at) WHERE status = 'paid';

	CREATE TABLE IF NOT EXISTS qr_payments (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		qr_code_id UUID NOT NULL REFERENCES qr_payment_codes(id) ON DELETE CASCADE,
		payer_id UUID NOT NULL REFERENCES users(id),
		receiver_id UUID NOT NULL REFERENCES users(id),
		merchant_id UUID REFERENCES qr_merchants(id) ON DELETE CASCADE,
		amount BIGINT NOT NULL,
		fee BIGINT NOT NULL DEFAULT 0,
		currency VARCHAR(10) DEFAULT 'CRC',
		status VARCHAR(20) DEFAULT 'pending',
		note TEXT,
		tx_id VARCHAR(100),
		location_id UUID REFERENCES merchant_locations(id) ON DELETE SET NULL,
		collected_by UUID REFERENCES users(id) ON DELETE SET NULL,
		charge_id UUID REFERENCES qr_charges(id),
		created_at TIMESTAMP DEFAULT NOW(),
		completed_at TIMESTAMP
	);

	-- Guarda contra la venta fantasma: dos escaneos concurrentes identicos no
	-- pueden dejar dos filas para un solo asiento.
	CREATE UNIQUE INDEX IF NOT EXISTS ux_qr_payments_txid
		ON qr_payments (tx_id) WHERE tx_id IS NOT NULL;

	-- Minimal service_providers (migration 001) — just the columns PayBill reads.
	CREATE TABLE IF NOT EXISTS service_providers (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		code VARCHAR(20) UNIQUE NOT NULL,
		name VARCHAR(100) NOT NULL,
		category VARCHAR(50) NOT NULL DEFAULT 'telecom',
		is_active BOOLEAN DEFAULT TRUE
	);

	-- payment_history (migration 003): el historial de recibos y recargas. Sin
	-- ella el servicio la escribia en vano (el error se descarta) y ninguna
	-- prueba podia ver si un reintento la duplicaba.
	CREATE TABLE IF NOT EXISTS payment_history (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		type VARCHAR(20) NOT NULL,
		provider_code VARCHAR(20) NOT NULL,
		provider_name VARCHAR(100) NOT NULL,
		client_id VARCHAR(50) NOT NULL,
		amount BIGINT NOT NULL,
		status VARCHAR(20) DEFAULT 'completed',
		created_at TIMESTAMPTZ DEFAULT NOW()
	);

	-- Marketplace (migration 005)
	CREATE TABLE IF NOT EXISTS marketplace_partners (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		code VARCHAR(50) NOT NULL UNIQUE,
		name VARCHAR(100) NOT NULL,
		category VARCHAR(30) NOT NULL,
		logo VARCHAR(100) DEFAULT '',
		color VARCHAR(20) DEFAULT '#000000',
		description TEXT DEFAULT '',
		active BOOLEAN DEFAULT TRUE,
		created_at TIMESTAMP DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS user_partner_connections (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		partner_code VARCHAR(50) NOT NULL REFERENCES marketplace_partners(code),
		connected_at TIMESTAMP DEFAULT NOW(),
		UNIQUE(user_id, partner_code)
	);
	CREATE TABLE IF NOT EXISTS ride_requests (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		partner_code VARCHAR(50) NOT NULL,
		pickup TEXT NOT NULL,
		destination TEXT NOT NULL,
		estimated_price BIGINT NOT NULL,
		estimated_time VARCHAR(30) NOT NULL,
		distance VARCHAR(30) NOT NULL,
		status VARCHAR(20) DEFAULT 'searching',
		driver_name VARCHAR(100),
		driver_rating DOUBLE PRECISION,
		driver_car VARCHAR(100),
		driver_plate VARCHAR(20),
		final_price BIGINT,
		created_at TIMESTAMP DEFAULT NOW(),
		completed_at TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS food_orders (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		partner_code VARCHAR(50) NOT NULL,
		restaurant_name VARCHAR(200) NOT NULL,
		subtotal BIGINT NOT NULL,
		delivery_fee BIGINT NOT NULL,
		total BIGINT NOT NULL,
		status VARCHAR(20) DEFAULT 'preparing',
		estimated_delivery VARCHAR(30) NOT NULL,
		created_at TIMESTAMP DEFAULT NOW(),
		completed_at TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS food_order_items (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		order_id UUID NOT NULL REFERENCES food_orders(id) ON DELETE CASCADE,
		name VARCHAR(200) NOT NULL,
		quantity INTEGER NOT NULL DEFAULT 1,
		price BIGINT NOT NULL
	);

	-- Loyalty (migration 006, points account + history) and the referral-bonus
	-- idempotency index (migration 051). GrantBonusOnce relies on
	-- uq_loyalty_tx_referral: without it ON CONFLICT DO NOTHING has nothing to
	-- hit and the bonus would be credited twice.
	CREATE TABLE IF NOT EXISTS loyalty_accounts (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
		total_points BIGINT DEFAULT 0,
		available_points BIGINT DEFAULT 0,
		lifetime_points BIGINT DEFAULT 0,
		tier VARCHAR(20) DEFAULT 'bronze',
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS loyalty_transactions (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		type VARCHAR(20) NOT NULL,
		points BIGINT NOT NULL,
		description TEXT DEFAULT '',
		ref_type VARCHAR(30),
		ref_id VARCHAR(100),
		created_at TIMESTAMPTZ DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_loyalty_tx_user ON loyalty_transactions(user_id, created_at DESC);

	-- Catalogo y canjes (migraciones 006 y 066). Faltaban aca: el canje nunca
	-- se habia probado contra la base, y fue justo el que pagaba con un codigo
	-- que nadie leia.
	CREATE TABLE IF NOT EXISTS loyalty_rewards (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		name VARCHAR(200) NOT NULL,
		description TEXT DEFAULT '',
		category VARCHAR(30) NOT NULL,
		points_cost BIGINT NOT NULL,
		image_url VARCHAR(500) DEFAULT '',
		partner_code VARCHAR(50),
		active BOOLEAN DEFAULT TRUE,
		stock INTEGER DEFAULT -1,
		expires_at TIMESTAMP,
		created_at TIMESTAMP DEFAULT NOW(),
		cashback_minor BIGINT CHECK (cashback_minor IS NULL OR cashback_minor > 0)
	);
	CREATE TABLE IF NOT EXISTS loyalty_redemptions (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		reward_id UUID NOT NULL REFERENCES loyalty_rewards(id),
		points BIGINT NOT NULL,
		status VARCHAR(20) DEFAULT 'pending',
		code VARCHAR(50),
		created_at TIMESTAMP DEFAULT NOW()
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uq_loyalty_tx_referral
		ON loyalty_transactions (ref_id) WHERE ref_type = 'referral';

	CREATE TABLE IF NOT EXISTS savings_goals (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name VARCHAR(120) NOT NULL,
		target_minor BIGINT NOT NULL,
		saved_minor BIGINT NOT NULL DEFAULT 0,
		currency VARCHAR(3) NOT NULL DEFAULT 'CRC',
		icon VARCHAR(40) NOT NULL DEFAULT 'piggy-bank',
		color VARCHAR(20) NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	-- Interest in a paid plan (migration 056). Not a subscription: nothing
	-- charges. The unique index is what makes registering twice one row.
	-- La 068 cambio el CHECK: plus, pro y analitica, conservando validas las
	-- filas viejas de negocio y cima.
	CREATE TABLE IF NOT EXISTS plan_interest (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		plan VARCHAR(16) NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT chk_plan_interest_plan CHECK (plan IN ('plus', 'pro', 'analitica', 'negocio', 'cima'))
	);
	ALTER TABLE plan_interest DROP CONSTRAINT IF EXISTS chk_plan_interest_plan;
	ALTER TABLE plan_interest ADD CONSTRAINT chk_plan_interest_plan
		CHECK (plan IN ('plus', 'pro', 'analitica', 'negocio', 'cima'));
	CREATE UNIQUE INDEX IF NOT EXISTS uq_plan_interest_user_plan
		ON plan_interest (user_id, plan);
	CREATE INDEX IF NOT EXISTS idx_plan_interest_created
		ON plan_interest (created_at DESC);

	-- Audit trail (migration 023, partitioned there; flat here). No FK to
	-- users, like production. details is plain JSONB: never PII.
	CREATE TABLE IF NOT EXISTS audit_logs (
		id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id       UUID,
		action        VARCHAR(64) NOT NULL,
		resource_type VARCHAR(64),
		resource_id   TEXT,
		ip_address    INET,
		user_agent    TEXT,
		details       JSONB DEFAULT '{}',
		risk_level    VARCHAR(16),
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_date  DATE NOT NULL DEFAULT CURRENT_DATE
	);
	CREATE INDEX IF NOT EXISTS idx_audit_action ON audit_logs (action, created_at DESC);

	-- Migracion 091: no se edita ni se borra fila por fila. La unica edicion
	-- aceptada es la desasociacion de una cuenta eliminada.
	CREATE OR REPLACE FUNCTION fn_audit_logs_sin_cambios()
	RETURNS TRIGGER AS $$
	BEGIN
		IF TG_OP = 'DELETE' THEN
			RAISE EXCEPTION 'audit_logs no se borra fila por fila: lo vencido se purga por particion'
				USING ERRCODE = 'restrict_violation';
		END IF;
		IF NEW.id            IS DISTINCT FROM OLD.id
		OR NEW.user_id       IS DISTINCT FROM OLD.user_id
		OR NEW.action        IS DISTINCT FROM OLD.action
		OR NEW.resource_type IS DISTINCT FROM OLD.resource_type
		OR NEW.resource_id   IS DISTINCT FROM OLD.resource_id
		OR NEW.risk_level    IS DISTINCT FROM OLD.risk_level
		OR NEW.created_at    IS DISTINCT FROM OLD.created_at
		OR NEW.created_date  IS DISTINCT FROM OLD.created_date
		OR NEW.ip_address    IS NOT NULL
		OR NEW.user_agent    IS NOT NULL
		OR NEW.details       IS DISTINCT FROM '{}'::jsonb
		THEN
			RAISE EXCEPTION 'audit_logs solo admite la desasociacion de una cuenta eliminada (ip, navegador y detalles en blanco)'
				USING ERRCODE = 'restrict_violation';
		END IF;
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql;

	DROP TRIGGER IF EXISTS trg_audit_logs_sin_cambios ON audit_logs;
	CREATE TRIGGER trg_audit_logs_sin_cambios
		BEFORE UPDATE OR DELETE ON audit_logs
		FOR EACH ROW EXECUTE FUNCTION fn_audit_logs_sin_cambios();

	-- Tablas que la eliminacion de cuenta (migracion 077) toca y que este esquema
	-- no declaraba. Mismas columnas y FK que las migraciones que las crean.
	CREATE TABLE IF NOT EXISTS user_devices (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		device_id VARCHAR(255) NOT NULL,
		device_name VARCHAR(100),
		device_type VARCHAR(50),
		device_model VARCHAR(100),
		os_version VARCHAR(50),
		app_version VARCHAR(20),
		push_token TEXT,
		is_trusted BOOLEAN DEFAULT FALSE,
		last_used_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		UNIQUE (user_id, device_id)
	);
	-- Migracion 001: la sesion apunta al dispositivo desde el que se abrio (sin
	-- ON DELETE, como alla). El CREATE de user_sessions de arriba no la traia.
	ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS device_id UUID REFERENCES user_devices(id);
	-- Migracion 085: la hora de la ultima accion de la persona en la sesion, y
	-- por que la cerro el servidor (en la sesion y en su refresh token).
	ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS last_activity_at TIMESTAMPTZ;
	ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS revoked_reason TEXT;
	ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS revoked_reason TEXT;
	CREATE TABLE IF NOT EXISTS linked_bank_accounts (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		bank_code VARCHAR(10) NOT NULL,
		bank_name VARCHAR(100) NOT NULL,
		account_type VARCHAR(20),
		account_number_encrypted BYTEA,
		iban_encrypted BYTEA,
		sinpe_phone VARCHAR(15),
		is_primary BOOLEAN DEFAULT FALSE,
		is_verified BOOLEAN DEFAULT FALSE,
		nickname VARCHAR(50),
		created_at TIMESTAMPTZ DEFAULT NOW(),
		verified_at TIMESTAMPTZ,
		sinpe_phone_hash VARCHAR(64)
	);
	CREATE TABLE IF NOT EXISTS budgets (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		label VARCHAR(100) NOT NULL,
		amount_limit BIGINT NOT NULL DEFAULT 0,
		amount_spent BIGINT NOT NULL DEFAULT 0,
		currency VARCHAR(3) NOT NULL DEFAULT 'CRC',
		icon VARCHAR(50),
		color VARCHAR(20),
		period VARCHAR(20),
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS saved_services (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		provider_id UUID REFERENCES service_providers(id),
		client_id VARCHAR(50) NOT NULL,
		nickname VARCHAR(100),
		auto_pay_enabled BOOLEAN DEFAULT FALSE,
		auto_pay_max_amount BIGINT,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS payment_history (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		type VARCHAR(30) NOT NULL,
		provider_code VARCHAR(20) NOT NULL,
		provider_name VARCHAR(100) NOT NULL,
		client_id VARCHAR(50) NOT NULL,
		amount BIGINT NOT NULL,
		status VARCHAR(20),
		created_at TIMESTAMPTZ DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS recurring_payments (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		label VARCHAR(200) NOT NULL,
		type VARCHAR(20) NOT NULL,
		amount BIGINT NOT NULL,
		currency VARCHAR(3) DEFAULT 'CRC',
		frequency VARCHAR(20) NOT NULL,
		next_date DATE NOT NULL,
		last_paid_date DATE,
		recipient_phone VARCHAR(15),
		recipient_name VARCHAR(100),
		service_provider_id VARCHAR(20),
		client_id VARCHAR(50),
		enabled BOOLEAN DEFAULT TRUE,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS regional_wallets (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		country_code VARCHAR(2) NOT NULL,
		currency VARCHAR(3) NOT NULL,
		balance BIGINT DEFAULT 0,
		active BOOLEAN DEFAULT TRUE,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW(),
		UNIQUE (user_id, country_code)
	);
	CREATE TABLE IF NOT EXISTS cross_border_transfers (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		sender_id UUID NOT NULL REFERENCES users(id),
		receiver_id UUID REFERENCES users(id),
		receiver_phone VARCHAR(20) NOT NULL,
		from_country VARCHAR(2) NOT NULL,
		to_country VARCHAR(2) NOT NULL,
		from_currency VARCHAR(3) NOT NULL,
		to_currency VARCHAR(3) NOT NULL,
		from_amount BIGINT NOT NULL,
		to_amount BIGINT NOT NULL,
		exchange_rate NUMERIC NOT NULL,
		fee BIGINT NOT NULL DEFAULT 0,
		status VARCHAR(20) DEFAULT 'pending',
		compliance_status VARCHAR(20) DEFAULT 'pending',
		created_at TIMESTAMPTZ DEFAULT NOW(),
		completed_at TIMESTAMPTZ,
		exchange_rate_id UUID,
		spread_bps_at_time INTEGER
	);
	CREATE TABLE IF NOT EXISTS card_transactions (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		card_id UUID NOT NULL REFERENCES virtual_cards(id) ON DELETE CASCADE,
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		amount BIGINT NOT NULL,
		currency VARCHAR(10) DEFAULT 'CRC',
		merchant_name VARCHAR(200) NOT NULL,
		category VARCHAR(30) NOT NULL,
		status VARCHAR(20) NOT NULL,
		decline_reason VARCHAR(200),
		created_at TIMESTAMPTZ DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS assistant_conversations (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title VARCHAR(120) NOT NULL DEFAULT '',
		messages JSONB NOT NULL DEFAULT '[]',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE TABLE IF NOT EXISTS identity_verifications (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		cedula_hash TEXT NOT NULL,
		verified_name TEXT,
		id_type TEXT,
		source TEXT NOT NULL,
		matched BOOLEAN NOT NULL,
		checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	-- Solicitudes de eliminacion hechas desde la web (migracion 077). Una base
	-- que sobrevivio a la version anterior de la 077 la trae sin la aceptacion
	-- del plazo: se recrea.
	DO $$ BEGIN
		IF to_regclass('public.account_deletion_requests') IS NOT NULL
		   AND NOT EXISTS (SELECT 1 FROM information_schema.columns
		                    WHERE table_name = 'account_deletion_requests' AND column_name = 'terms_accepted_at') THEN
			DROP TABLE account_deletion_requests;
		END IF;
	END $$;
	CREATE TABLE IF NOT EXISTS account_deletion_requests (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		contact_kind VARCHAR(8) NOT NULL,
		contact_hash VARCHAR(64) NOT NULL,
		user_id UUID REFERENCES users(id),
		status VARCHAR(24) NOT NULL DEFAULT 'pending_verification',
		verification_hash VARCHAR(64),
		verification_attempts INTEGER NOT NULL DEFAULT 0,
		verification_expires_at TIMESTAMPTZ,
		terms_accepted_at TIMESTAMPTZ NOT NULL,
		result_code VARCHAR(40),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		verified_at TIMESTAMPTZ,
		processed_at TIMESTAMPTZ,
		processed_by UUID REFERENCES users(id),
		CONSTRAINT chk_adr_contact_kind CHECK (contact_kind IN ('email', 'phone')),
		CONSTRAINT chk_adr_status CHECK (status IN
			('pending_verification', 'verified', 'scheduled', 'blocked', 'rejected', 'expired', 'cancelled')),
		CONSTRAINT chk_adr_attempts CHECK (verification_attempts >= 0)
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uq_adr_contacto_abierto
		ON account_deletion_requests (contact_hash)
		WHERE status IN ('pending_verification', 'verified');

	-- La bandeja de la respuesta escrita (migracion 083).
	CREATE TABLE IF NOT EXISTS account_deletion_responses (
		id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id         UUID NOT NULL REFERENCES users(id),
		request_id      UUID,
		kind            VARCHAR(12) NOT NULL,
		deletion_due_at TIMESTAMPTZ,
		blockers        TEXT[] NOT NULL DEFAULT '{}',
		email_enc       BYTEA,
		email_unconfirmed BOOLEAN NOT NULL DEFAULT false,
		respond_by      TIMESTAMPTZ NOT NULL,
		attempts        INTEGER NOT NULL DEFAULT 0,
		next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		last_error      VARCHAR(16),
		escalated_at    TIMESTAMPTZ,
		delivered_at    TIMESTAMPTZ,
		delivered_via   VARCHAR(8),
		delivered_by    UUID REFERENCES users(id),
		delivery_note   TEXT,
		cancelled_at    TIMESTAMPTZ,
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT chk_adresp_kind CHECK (kind IN ('scheduled', 'blocked', 'rejected', 'undecided')),
		CONSTRAINT chk_adresp_sin_decidir CHECK (kind <> 'undecided' OR (request_id IS NOT NULL AND delivered_at IS NULL)),
		CONSTRAINT chk_adresp_fecha CHECK (kind <> 'scheduled' OR deletion_due_at IS NOT NULL),
		CONSTRAINT chk_adresp_intentos CHECK (attempts >= 0),
		CONSTRAINT chk_adresp_error CHECK (last_error IS NULL OR last_error IN ('no_channel', 'send_failed')),
		CONSTRAINT chk_adresp_via CHECK (delivered_via IS NULL OR delivered_via IN ('email', 'manual')),
		CONSTRAINT chk_adresp_entregada CHECK ((delivered_at IS NULL) = (delivered_via IS NULL)),
		CONSTRAINT chk_adresp_manual CHECK (delivered_via IS DISTINCT FROM 'manual' OR delivered_by IS NOT NULL),
		CONSTRAINT chk_adresp_una_salida CHECK (delivered_at IS NULL OR cancelled_at IS NULL)
	);
	-- Una base de pruebas que sobrevivio a la primera version de la 083.
	ALTER TABLE account_deletion_responses ADD COLUMN IF NOT EXISTS email_unconfirmed BOOLEAN NOT NULL DEFAULT false;
	ALTER TABLE account_deletion_responses ADD COLUMN IF NOT EXISTS request_id UUID;
	ALTER TABLE account_deletion_responses DROP CONSTRAINT IF EXISTS chk_adresp_kind;
	ALTER TABLE account_deletion_responses ADD CONSTRAINT chk_adresp_kind CHECK (kind IN ('scheduled', 'blocked', 'rejected', 'undecided'));
	ALTER TABLE account_deletion_responses DROP CONSTRAINT IF EXISTS chk_adresp_sin_decidir;
	ALTER TABLE account_deletion_responses ADD CONSTRAINT chk_adresp_sin_decidir CHECK (kind <> 'undecided' OR (request_id IS NOT NULL AND delivered_at IS NULL));
	DROP INDEX IF EXISTS idx_adresp_solicitud;
	CREATE UNIQUE INDEX IF NOT EXISTS uq_adresp_solicitud ON account_deletion_responses (request_id) WHERE request_id IS NOT NULL;

	-- La identidad que se conserva al cerrar una cuenta (migracion 077).
	CREATE TABLE IF NOT EXISTS closed_account_records (
		user_id        UUID PRIMARY KEY REFERENCES users(id),
		first_name     VARCHAR(100),
		last_name      VARCHAR(100),
		birth_date     DATE,
		birth_date_enc BYTEA,
		cedula_hash    VARCHAR(64),
		cedula_enc     BYTEA,
		phone_hash     VARCHAR(64),
		phone_enc      BYTEA,
		email_hash     VARCHAR(64),
		email_enc      BYTEA,
		closed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		dissociated_at TIMESTAMPTZ,
		CONSTRAINT chk_car_desasociada_vacia CHECK (
			dissociated_at IS NULL
			OR (first_name IS NULL AND last_name IS NULL AND birth_date IS NULL
			    AND birth_date_enc IS NULL AND cedula_hash IS NULL AND cedula_enc IS NULL
			    AND phone_hash IS NULL AND phone_enc IS NULL
			    AND email_hash IS NULL AND email_enc IS NULL))
	);

	-- Columnas y tabla de produccion que la desasociacion vacia y que este
	-- esquema no declaraba: transactions las trae desde la 001, y
	-- sinpe_history_archive es la copia plana que dejo la 023.
	ALTER TABLE transactions ADD COLUMN IF NOT EXISTS counterparty_account VARCHAR(50);
	ALTER TABLE transactions ADD COLUMN IF NOT EXISTS location_lat DECIMAL(10,8);
	ALTER TABLE transactions ADD COLUMN IF NOT EXISTS location_lng DECIMAL(11,8);
	CREATE TABLE IF NOT EXISTS sinpe_history_archive (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id UUID NOT NULL,
		phone VARCHAR(15) NOT NULL,
		contact_name VARCHAR(100) NOT NULL,
		amount BIGINT NOT NULL,
		fee BIGINT DEFAULT 0,
		type VARCHAR(20) NOT NULL,
		status VARCHAR(20) DEFAULT 'completed',
		description TEXT,
		created_at TIMESTAMPTZ DEFAULT NOW()
	);
	`

	if _, err := pool.Exec(ctx, schema); err != nil {
		return err
	}
	// Mirror migration 034: convert any naive TIMESTAMP column to TIMESTAMPTZ so
	// the test schema matches production and is immune to the DB server timezone.
	_, err := pool.Exec(ctx, `
	DO $$
	DECLARE r RECORD;
	BEGIN
		FOR r IN
			SELECT c.table_name, c.column_name
			FROM information_schema.columns c
			JOIN information_schema.tables t
				ON t.table_schema = c.table_schema AND t.table_name = c.table_name
			WHERE c.table_schema = 'public'
				AND t.table_type = 'BASE TABLE'
				AND c.data_type = 'timestamp without time zone'
		LOOP
			EXECUTE format(
				'ALTER TABLE public.%I ALTER COLUMN %I TYPE timestamptz USING %I AT TIME ZONE ''UTC''',
				r.table_name, r.column_name, r.column_name);
		END LOOP;
	END $$;`)
	return err
}

func truncateAll(ctx context.Context, pool *pgxpool.Pool) error {
	tables := []string{
		"account_deletion_responses", "account_deletion_requests", "closed_account_records", "sinpe_history_archive",
		"identity_verifications", "payment_history",
		"assistant_conversations", "card_transactions", "cross_border_transfers",
		"regional_wallets", "user_devices", "linked_bank_accounts",
		"recurring_payments", "saved_services", "budgets",
		"sinpe_history", "sinpe_contacts",
		"crypto_price_alerts", "crypto_staking", "crypto_platform_fees", "crypto_transactions", "crypto_assets",
		"uif_reports", "uif_movimientos", "uif_cierres", "tipo_de_cambio_diario",
		"fraud_alerts", "fraud_assessments", "user_risk_profiles", "fraud_rules",
		"sanction_screenings", "kyc_documents", "kyc_verifications",
		"webhook_deliveries", "webhook_endpoints", "api_keys",
		"push_subscriptions", "push_dispositivos", "notification_history",
		"escrow_agreements",
		"split_shares", "split_groups",
		"payouts",
		"merchant_staff", "merchant_catalog_items", "merchant_locations",
		"qr_charge_lightning", "merchant_payment_methods",
		"qr_payments", "qr_charges", "qr_payment_codes", "qr_merchants",
		"payment_history", "service_providers",
		"food_order_items", "food_orders", "ride_requests",
		"user_partner_connections", "marketplace_partners",
		"savings_goals",
		"virtual_cards",
		"plan_interest",
		"loyalty_redemptions", "loyalty_rewards",
		"loyalty_transactions", "loyalty_accounts",
		"journal_entries", "journal_postings",
		"transactions",
		"totp_recovery_codes", "user_totp",
		"mfa_challenges", "password_reset_tokens", "refresh_tokens",
		"user_sessions", "wallets",
		"ledger_accounts",
		"audit_logs",
		"exchange_rates",
		"users",
	}
	// Una prueba toca una docena de estas ~80 tablas, no todas. Antes se hacia un
	// TRUNCATE por tabla, cada uno su propia transaccion con su propio commit y
	// su fsync, y TRUNCATE no es barato ni sobre una tabla vacia (crea archivos
	// nuevos para la tabla, sus indices y su TOAST): ~80 commits por limpieza y
	// dos limpiezas por prueba (al arrancar y al cerrar), unos 340 ms cada una
	// medidos en CI. Ahora una sola consulta dice cuales tienen filas y un solo
	// TRUNCATE las limpia junto con el sembrado, en una transaccion. El resultado
	// es el mismo: todas quedan vacias.
	vistas := make(map[string]bool, len(tables))
	sondas := make([]string, 0, len(tables))
	for _, tbl := range tables {
		if vistas[tbl] {
			continue
		}
		vistas[tbl] = true
		sondas = append(sondas, fmt.Sprintf("SELECT '%[1]s' AS tabla WHERE EXISTS (SELECT 1 FROM %[1]s)", tbl)) //nolint:gosec // test-only, fixed table list
	}
	filas, err := pool.Query(ctx, strings.Join(sondas, " UNION ALL "))
	if err != nil {
		return fmt.Errorf("probe tables with rows: %w", err)
	}
	var conFilas []string
	for filas.Next() {
		var tbl string
		if err := filas.Scan(&tbl); err != nil {
			filas.Close()
			return fmt.Errorf("scan table with rows: %w", err)
		}
		conFilas = append(conFilas, tbl)
	}
	filas.Close()
	if err := filas.Err(); err != nil {
		return fmt.Errorf("probe tables with rows: %w", err)
	}

	limpieza := ""
	if len(conFilas) > 0 {
		limpieza = "TRUNCATE TABLE " + strings.Join(conFilas, ", ") + " CASCADE;"
	}
	// Re-seed system ledger accounts after truncate (same transaction: the
	// statements run as one implicit transaction in the simple protocol).
	if _, err := pool.Exec(ctx, limpieza+`
		INSERT INTO ledger_accounts (code, type, currency, normal_balance) VALUES
			('SYSTEM:FEES:CRC',      'system_fee', 'CRC', 'credit'),
			('SYSTEM:FEES:USD',      'system_fee', 'USD', 'credit'),
			('SYSTEM:SUSPENSE:CRC',  'suspense',   'CRC', 'credit'),
			('SYSTEM:SUSPENSE:USD',  'suspense',   'USD', 'credit'),
			('SYSTEM:EXTERNAL:CRC',  'external',   'CRC', 'credit'),
			('SYSTEM:EXTERNAL:USD',  'external',   'USD', 'credit'),
			('SYSTEM:RESERVE:CRC',   'reserve',    'CRC', 'debit'),
			('SYSTEM:RESERVE:USD',   'reserve',    'USD', 'debit'),
			('SYSTEM:ESCROW:CRC',    'escrow',     'CRC', 'credit'),
			('SYSTEM:ESCROW:USD',    'escrow',     'USD', 'credit'),
			('SYSTEM:SAVINGS:CRC',   'savings',    'CRC', 'credit'),
			('SYSTEM:SAVINGS:USD',   'savings',    'USD', 'credit'),
			('SYSTEM:EXTERNAL:MOCK:CRC', 'external', 'CRC', 'credit'),
			('SYSTEM:EXTERNAL:MOCK:USD', 'external', 'USD', 'credit'),
			('SYSTEM:PROMOTIONS:CRC', 'promotions', 'CRC', 'credit'),
			('SYSTEM:CAPITAL:CRC',   'capital',    'CRC', 'debit'),
			('SYSTEM:CAPITAL:USD',   'capital',    'USD', 'debit'),
			('SYSTEM:REVIEW:CRC',    'suspense',   'CRC', 'credit'),
			('SYSTEM:REVIEW:USD',    'suspense',   'USD', 'credit')
		ON CONFLICT (code) DO NOTHING
	`); err != nil {
		return fmt.Errorf("truncate and re-seed system ledger accounts: %w", err)
	}
	return nil
}

// SeedTestUser creates a test user with wallet and returns the user ID.
func SeedTestUser(t *testing.T, pool *pgxpool.Pool, cedula, passwordHash string) string {
	t.Helper()

	userID := "00000000-0000-0000-0000-000000000001"
	walletID := "00000000-0000-0000-0000-000000000101"

	ctx := context.Background()

	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, cedula_enc, cedula_hash, phone_enc, phone_hash, first_name, last_name, password_hash, status, kyc_level)
		 VALUES ($1, fn_pii_encrypt($2), fn_pii_hmac($2), fn_pii_encrypt('+50688881234'), fn_pii_hmac('+50688881234'), 'Test', 'User', $3, 'active', 1)
		 ON CONFLICT (id) DO NOTHING`,
		userID, cedula, passwordHash,
	); err != nil {
		t.Fatalf("Failed to seed test user: %v", err)
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO wallets (id, user_id, balance_crc, balance_usd)
		 VALUES ($1, $2, 250000000, 50000)
		 ON CONFLICT (user_id) DO NOTHING`,
		walletID, userID,
	); err != nil {
		t.Fatalf("Failed to seed test wallet: %v", err)
	}

	// Provision ledger accounts for this user.
	if _, err := pool.Exec(ctx,
		`INSERT INTO ledger_accounts (code, type, user_id, currency, normal_balance)
		 VALUES ('USER:'||$1||':CRC','user_wallet',$1::uuid,'CRC','credit'),
		        ('USER:'||$1||':USD','user_wallet',$1::uuid,'USD','credit')
		 ON CONFLICT (code) DO NOTHING`,
		userID,
	); err != nil {
		t.Fatalf("provision ledger accounts: %v", err)
	}

	// Seed opening balance in the journal so reconciliation matches.
	postID := "00000000-0000-0000-0000-000000000abc"
	_, _ = pool.Exec(ctx,
		`INSERT INTO journal_postings (id, description) VALUES ($1::uuid,'SEED_OPENING')
		 ON CONFLICT DO NOTHING`,
		postID,
	)
	_, _ = pool.Exec(ctx, `
		INSERT INTO journal_entries (posting_id, account_id, direction, amount_minor, currency)
		SELECT $1::uuid, la.id, 'credit', 250000000, 'CRC'
		FROM ledger_accounts la WHERE la.user_id = $2::uuid AND la.currency='CRC'`,
		postID, userID,
	)
	_, _ = pool.Exec(ctx, `
		INSERT INTO journal_entries (posting_id, account_id, direction, amount_minor, currency)
		SELECT $1::uuid, la.id, 'debit', 250000000, 'CRC'
		FROM ledger_accounts la WHERE la.code='SYSTEM:RESERVE:CRC'`,
		postID,
	)

	return userID
}

// SeedTestUser2 creates a second test user for transfer tests.
// SeedTestUser3 es un SEGUNDO PAGADOR. Hace falta para las pruebas de carrera:
// dos personas compitiendo por el mismo cobro no se pueden simular con un solo
// usuario, porque la llave de idempotencia lleva el pagador adentro.
func SeedTestUser3(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()

	userID := "00000000-0000-0000-0000-000000000003"
	walletID := "00000000-0000-0000-0000-000000000103"

	ctx := context.Background()

	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, cedula_enc, cedula_hash, phone_enc, phone_hash, first_name, last_name, password_hash, status, kyc_level, role)
		 VALUES ($1, fn_pii_encrypt('700000003'), fn_pii_hmac('700000003'), fn_pii_encrypt('+50688885003'), fn_pii_hmac('+50688885003'), 'Segunda', 'Pagadora', 'dummy_hash', 'active', 1, 'user')
		 ON CONFLICT (id) DO NOTHING`,
		userID,
	); err != nil {
		t.Fatalf("Failed to seed test user 3: %v", err)
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO wallets (id, user_id, balance_crc, balance_usd)
		 VALUES ($1, $2, 100000000, 20000)
		 ON CONFLICT (user_id) DO NOTHING`,
		walletID, userID,
	); err != nil {
		t.Fatalf("Failed to seed test wallet 3: %v", err)
	}

	_, _ = pool.Exec(ctx,
		`INSERT INTO ledger_accounts (code, type, user_id, currency, normal_balance)
		 VALUES ('USER:'||$1||':CRC','user_wallet',$1::uuid,'CRC','credit'),
		        ('USER:'||$1||':USD','user_wallet',$1::uuid,'USD','credit')
		 ON CONFLICT (code) DO NOTHING`,
		userID,
	)

	postID := "00000000-0000-0000-0000-000000000fed"
	_, _ = pool.Exec(ctx,
		`INSERT INTO journal_postings (id, description) VALUES ($1::uuid,'SEED_OPENING_U3')
		 ON CONFLICT DO NOTHING`,
		postID,
	)
	_, _ = pool.Exec(ctx, `
		INSERT INTO journal_entries (posting_id, account_id, direction, amount_minor, currency)
		SELECT $1::uuid, la.id, 'credit', 100000000, 'CRC'
		FROM ledger_accounts la WHERE la.user_id = $2::uuid AND la.currency='CRC'`,
		postID, userID,
	)
	_, _ = pool.Exec(ctx, `
		INSERT INTO journal_entries (posting_id, account_id, direction, amount_minor, currency)
		SELECT $1::uuid, la.id, 'debit', 100000000, 'CRC'
		FROM ledger_accounts la WHERE la.code='SYSTEM:RESERVE:CRC'`,
		postID,
	)

	return userID
}

func SeedTestUser2(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()

	userID := "00000000-0000-0000-0000-000000000002"
	walletID := "00000000-0000-0000-0000-000000000102"

	ctx := context.Background()

	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, cedula_enc, cedula_hash, phone_enc, phone_hash, first_name, last_name, password_hash, status, kyc_level, role)
		 VALUES ($1, fn_pii_encrypt('700000000'), fn_pii_hmac('700000000'), fn_pii_encrypt('+50688885678'), fn_pii_hmac('+50688885678'), 'Admin', 'User', 'dummy_hash', 'active', 1, 'admin')
		 ON CONFLICT (id) DO NOTHING`,
		userID,
	); err != nil {
		t.Fatalf("Failed to seed test user 2: %v", err)
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO wallets (id, user_id, balance_crc, balance_usd)
		 VALUES ($1, $2, 100000000, 20000)
		 ON CONFLICT (user_id) DO NOTHING`,
		walletID, userID,
	); err != nil {
		t.Fatalf("Failed to seed test wallet 2: %v", err)
	}

	_, _ = pool.Exec(ctx,
		`INSERT INTO ledger_accounts (code, type, user_id, currency, normal_balance)
		 VALUES ('USER:'||$1||':CRC','user_wallet',$1::uuid,'CRC','credit'),
		        ('USER:'||$1||':USD','user_wallet',$1::uuid,'USD','credit')
		 ON CONFLICT (code) DO NOTHING`,
		userID,
	)

	postID := "00000000-0000-0000-0000-000000000def"
	_, _ = pool.Exec(ctx,
		`INSERT INTO journal_postings (id, description) VALUES ($1::uuid,'SEED_OPENING_U2')
		 ON CONFLICT DO NOTHING`,
		postID,
	)
	_, _ = pool.Exec(ctx, `
		INSERT INTO journal_entries (posting_id, account_id, direction, amount_minor, currency)
		SELECT $1::uuid, la.id, 'credit', 100000000, 'CRC'
		FROM ledger_accounts la WHERE la.user_id = $2::uuid AND la.currency='CRC'`,
		postID, userID,
	)
	_, _ = pool.Exec(ctx, `
		INSERT INTO journal_entries (posting_id, account_id, direction, amount_minor, currency)
		SELECT $1::uuid, la.id, 'debit', 100000000, 'CRC'
		FROM ledger_accounts la WHERE la.code='SYSTEM:RESERVE:CRC'`,
		postID,
	)

	return userID
}
