package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PublicConsentRecord captures an explicit Privacy Policy / Terms consent event
// submitted from a public web form (contact, booking, signup).
type PublicConsentRecord struct {
	ID                   uuid.UUID
	Source               string
	InquiryID            string
	EmailSHA256          string
	ConsentPrivacyTerms  bool
	MarketingOptIn       bool
	ConsentNoticeVersion string
	IPSHA256             string
	UserAgentSHA256      string
	ConsentedAt          time.Time
}

// HashConsentIdentifier computes a deterministic lowercase SHA-256 hex digest
// so consent proofs can be queried or erased without retaining raw PII for anonymous visitors.
func HashConsentIdentifier(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

// RecordPublicConsent persists a public Privacy Policy & Terms consent ledger entry
// using a privileged system transaction compliant with FORCE ROW LEVEL SECURITY.
func (r *Repository) RecordPublicConsent(ctx context.Context, rec PublicConsentRecord) (uuid.UUID, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return uuid.Nil, fmt.Errorf("database client unavailable")
	}
	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	if strings.TrimSpace(rec.ConsentNoticeVersion) == "" {
		rec.ConsentNoticeVersion = "2026-12"
	}
	if rec.ConsentedAt.IsZero() {
		rec.ConsentedAt = time.Now().UTC()
	}

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.public_consent_records (
				id,
				source,
				inquiry_id,
				email_sha256,
				consent_privacy_terms,
				marketing_opt_in,
				consent_notice_version,
				ip_sha256,
				user_agent_sha256,
				consented_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`,
			rec.ID,
			strings.TrimSpace(rec.Source),
			strings.TrimSpace(rec.InquiryID),
			strings.TrimSpace(rec.EmailSHA256),
			rec.ConsentPrivacyTerms,
			rec.MarketingOptIn,
			strings.TrimSpace(rec.ConsentNoticeVersion),
			strings.TrimSpace(rec.IPSHA256),
			strings.TrimSpace(rec.UserAgentSHA256),
			rec.ConsentedAt.UTC(),
		)
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	return rec.ID, nil
}
