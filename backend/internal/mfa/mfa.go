// Package mfa enforces multi-factor challenges for high-risk operations.
// The frontend issues a code via biometric/OTP path, the backend verifies
// the code's hash against an active mfa_challenges row. The transaction
// service consults Service.HasVerifiedMFA before posting movements above
// the threshold.
package mfa

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kiramopay/backend/internal/audit"
	"github.com/kiramopay/backend/internal/messaging"
)

// Service is the MFA orchestrator: issue + verify challenges, enforce
// thresholds, and manage TOTP (authenticator-app) enrollment.
type Service struct {
	db           *pgxpool.Pool
	thresholdCRC int64
	thresholdUSD int64
	verifyWindow time.Duration
	totpAEAD     cipher.AEAD // nil if no encryption key configured → TOTP disabled
	// sms delivers the step-up code; phoneLookup resolves the user's phone. Both
	// nil unless an SMS provider is wired, in which case IssueChallenge sends the
	// code and the handler no longer echoes it (except in dev).
	sms         messaging.SMSSender
	phoneLookup PhoneLookup
	// auditLogger deja rastro de los cambios del segundo factor. Encenderlo y
	// apagarlo cambia la fuerza con la que se protege la cuenta, asi que
	// pertenece al mismo registro que un cambio de contrasena. Nil-safe.
	auditLogger *audit.Logger
}

// audita registra un evento si hay logger. Los eventos del segundo factor no
// llevan detalles: el secreto, los codigos y el codigo tecleado jamas entran al
// rastro, que es JSONB sin cifrar.
func (s *Service) audita(userID, action, risk string) {
	if s.auditLogger == nil {
		return
	}
	s.auditLogger.Log(audit.Event{
		UserID:       userID,
		Action:       action,
		ResourceType: "user_totp",
		ResourceID:   userID,
		RiskLevel:    risk,
	})
}

// PhoneLookup resolves a user's E.164 phone for step-up code delivery.
type PhoneLookup func(ctx context.Context, userID string) (string, error)

// Desde estos montos, inclusive, una operacion pide el segundo factor. La
// cuenta con la que revisan las tiendas tiene menos que esto en cada moneda a
// proposito (internal/revision): quien revisa no puede recibir un codigo.
const (
	UmbralCRC int64 = 10_000_000 // 100.000 CRC, en centimos
	UmbralUSD int64 = 20_000     // 200 USD, en centavos
)

// Config knobs.
type Config struct {
	ThresholdCRCMinor int64         // default UmbralCRC
	ThresholdUSDMinor int64         // default UmbralUSD
	VerifyWindow      time.Duration // how long a verified challenge stays valid
	// TOTPEncryptionKey encrypts authenticator secrets at rest. Any non-empty
	// value works (it is hashed to a 32-byte AES-256 key); derive it from
	// JWT_SECRET in production. Empty disables TOTP enrollment.
	TOTPEncryptionKey []byte
	// SMS delivers the step-up code; PhoneLookup resolves the user's phone. Both
	// optional: leave nil to keep the dev-echo behavior (no SMS provider).
	SMS         messaging.SMSSender
	PhoneLookup PhoneLookup
	// AuditLogger registra los cambios del segundo factor. Opcional.
	AuditLogger *audit.Logger
}

func NewService(db *pgxpool.Pool, cfg *Config) *Service {
	if cfg == nil {
		cfg = &Config{}
	}
	if cfg.ThresholdCRCMinor <= 0 {
		cfg.ThresholdCRCMinor = UmbralCRC
	}
	if cfg.ThresholdUSDMinor <= 0 {
		cfg.ThresholdUSDMinor = UmbralUSD
	}
	if cfg.VerifyWindow <= 0 {
		cfg.VerifyWindow = 5 * time.Minute
	}
	s := &Service{
		db:           db,
		thresholdCRC: cfg.ThresholdCRCMinor,
		thresholdUSD: cfg.ThresholdUSDMinor,
		verifyWindow: cfg.VerifyWindow,
		sms:          cfg.SMS,
		phoneLookup:  cfg.PhoneLookup,
		auditLogger:  cfg.AuditLogger,
	}
	if len(cfg.TOTPEncryptionKey) > 0 {
		key := sha256.Sum256(cfg.TOTPEncryptionKey)
		block, err := aes.NewCipher(key[:])
		if err == nil {
			if aead, err := cipher.NewGCM(block); err == nil {
				s.totpAEAD = aead
			}
		}
	}
	return s
}

// IsMFARequired implements transaction.MFAEnforcer.
func (s *Service) IsMFARequired(amountMinor int64, currency string) bool {
	switch currency {
	case "CRC":
		return amountMinor >= s.thresholdCRC
	case "USD":
		return amountMinor >= s.thresholdUSD
	default:
		return amountMinor >= s.thresholdCRC
	}
}

// HasVerifiedMFA atomically CONSUMES one recently-verified, not-yet-consumed
// challenge for the (user, purpose) tuple still within the verify window, and
// reports whether one was found. Consuming makes each verification single-use:
// one OTP/TOTP verification authorizes exactly ONE high-value money movement,
// instead of an unbounded series of movements during the time window. The
// FOR UPDATE SKIP LOCKED claim means two concurrent high-value actions cannot
// both ride the same verification.
func (s *Service) HasVerifiedMFA(ctx context.Context, userID, purpose string) (bool, error) {
	var id string
	err := s.db.QueryRow(ctx,
		`UPDATE mfa_challenges SET consumed_at = NOW()
		 WHERE id = (
		     SELECT id FROM mfa_challenges
		     WHERE user_id = $1::uuid
		       AND purpose = $2
		       AND verified_at IS NOT NULL
		       AND consumed_at IS NULL
		       AND verified_at > NOW() - make_interval(secs => $3)
		     ORDER BY verified_at DESC
		     LIMIT 1
		     FOR UPDATE SKIP LOCKED
		 )
		 RETURNING id::text`,
		userID, purpose, s.verifyWindow.Seconds(),
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// IssueChallenge generates a 6-digit code and stores the hash. The plaintext
// code is returned ONCE to the caller, which must deliver it OOB
// (push notification / biometric assertion / SMS). Code lives for 5 minutes.
func (s *Service) IssueChallenge(ctx context.Context, userID, purpose string, metadata string) (string, error) {
	code, err := randomSixDigit()
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(code))
	id := uuid.New().String()
	if metadata == "" {
		metadata = "{}"
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO mfa_challenges (id, user_id, purpose, code_hash, metadata, expires_at)
		 VALUES ($1::uuid, $2::uuid, $3, $4, $5::jsonb, $6)`,
		id, userID, purpose, hex.EncodeToString(hash[:]), metadata, time.Now().Add(5*time.Minute),
	)
	if err != nil {
		return "", fmt.Errorf("insert challenge: %w", err)
	}
	// Deliver the code by SMS when a provider is wired. Without one the handler
	// echoes it in dev only. A delivery failure is surfaced so the UI can prompt a
	// retry rather than wait for a code that never arrives.
	if s.sms != nil && s.phoneLookup != nil {
		phone, perr := s.phoneLookup(ctx, userID)
		if perr != nil {
			return "", fmt.Errorf("resolve phone: %w", perr)
		}
		if phone == "" {
			return "", fmt.Errorf("no phone on file for step-up delivery")
		}
		if serr := s.sms.SendSMS(ctx, phone, messaging.StepUpSMS(code)); serr != nil {
			return "", fmt.Errorf("deliver code: %w", serr)
		}
	}
	return code, nil
}

// VerifyChallenge checks the supplied code for an active challenge.
func (s *Service) VerifyChallenge(ctx context.Context, userID, purpose, code string) (bool, error) {
	hash := sha256.Sum256([]byte(code))
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var (
		id          string
		storedHash  string
		attempts    int
		maxAttempts int
	)
	err = tx.QueryRow(ctx,
		`SELECT id::text, code_hash, attempts, max_attempts
		 FROM mfa_challenges
		 WHERE user_id = $1::uuid AND purpose = $2
		   AND verified_at IS NULL AND expires_at > NOW()
		 ORDER BY created_at DESC
		 LIMIT 1
		 FOR UPDATE`,
		userID, purpose,
	).Scan(&id, &storedHash, &attempts, &maxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	supplied := hex.EncodeToString(hash[:])
	if storedHash == supplied {
		_, err = tx.Exec(ctx,
			`UPDATE mfa_challenges SET verified_at = NOW() WHERE id = $1::uuid`, id)
		if err != nil {
			return false, err
		}
		return true, tx.Commit(ctx)
	}
	newAttempts := attempts + 1
	if newAttempts >= maxAttempts {
		_, _ = tx.Exec(ctx,
			`UPDATE mfa_challenges SET attempts = $2, expires_at = NOW() WHERE id = $1::uuid`,
			id, newAttempts)
	} else {
		_, _ = tx.Exec(ctx,
			`UPDATE mfa_challenges SET attempts = $2 WHERE id = $1::uuid`, id, newAttempts)
	}
	return false, tx.Commit(ctx)
}

func randomSixDigit() (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	// Map 3 bytes (24 bits) into 0..999999 by taking modulo. Slight bias
	// (negligible for 6 digits) — fine for OTP not security key material.
	n := uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
	return fmt.Sprintf("%06d", n%1_000_000), nil
}
