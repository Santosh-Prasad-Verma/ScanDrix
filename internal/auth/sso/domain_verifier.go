// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package sso

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

const (
	// DefaultDomainTokenTTL defines the lifespan for a pending domain verification token (24 hours).
	DefaultDomainTokenTTL = 24 * time.Hour
	// DefaultDomainVerifiedTTL defines how long a verified domain status remains active (30 days).
	DefaultDomainVerifiedTTL = 30 * 24 * time.Hour

	// TXTRecordPrefix specifies the DNS TXT record prefix expected during live DNS challenges.
	TXTRecordPrefix = "scandrix-domain-verification="
)

var (
	ErrInvalidDomain          = errors.New("invalid or empty domain name")
	ErrInvalidContactEmail    = errors.New("invalid contact email address")
	ErrDomainMismatch         = errors.New("contact email domain must match the domain being verified")
	ErrTokenNotFoundOrExpired = errors.New("domain verification token not found or expired")
	ErrDNSTXTRecordNotFound   = errors.New("matching DNS TXT record not found on domain")
)

// DNSResolver defines the contract for looking up TXT records from authoritative nameservers.
type DNSResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// DefaultDNSResolver wraps net.DefaultResolver for production DNS lookups.
type DefaultDNSResolver struct {
	resolver *net.Resolver
}

func NewDefaultDNSResolver() *DefaultDNSResolver {
	return &DefaultDNSResolver{
		resolver: net.DefaultResolver,
	}
}

func (r *DefaultDNSResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return r.resolver.LookupTXT(ctx, name)
}

// DomainVerificationStore persists domain ownership challenges and verified records across replicas.
type DomainVerificationStore interface {
	SaveSSODomainChallenge(ctx context.Context, wsID uuid.UUID, domain, verifiedByEmail, emailTokenHash, txtHost, txtExpected string, expiresAt time.Time) error
	MarkSSODomainVerifiedByDNS(ctx context.Context, wsID uuid.UUID, domain string, verifiedAt, expiresAt time.Time) error
	ConfirmSSODomainTokenHash(ctx context.Context, wsID uuid.UUID, tokenHash string, verifiedAt, expiresAt time.Time) (domain string, verifiedByEmail string, ok bool, err error)
	GetSSODomainVerification(ctx context.Context, wsID uuid.UUID, domain string) (verified bool, verifiedByEmail string, verifiedAt *time.Time, txtHost, txtExpected string, expiresAt time.Time, found bool, err error)
}

// DomainVerificationRecord stores domain verification metadata and state.
// Security: Token is never serialized in HTTP JSON responses (json:"-"); only out-of-band
// channels (email verification links) carry it, while DNS TXT challenges use TXTRecordExpected.
type DomainVerificationRecord struct {
	Domain            string     `json:"domain"`
	WorkspaceID       uuid.UUID  `json:"workspace_id"`
	Verified          bool       `json:"verified"`
	VerifiedByEmail   string     `json:"verified_by_email,omitempty"`
	VerifiedAt        *time.Time `json:"verified_at,omitempty"`
	Token             string     `json:"-"`
	TXTRecordExpected string     `json:"txt_record_expected"`
	TXTRecordHost     string     `json:"txt_record_host"`
	ExpiresAt         time.Time  `json:"expires_at"`
}

// DomainVerifierService manages enterprise SSO domain ownership challenges.
type DomainVerifierService struct {
	mu          sync.RWMutex
	dnsResolver DNSResolver
	store       DomainVerificationStore
	records     map[string]*DomainVerificationRecord // "wsID:domain" -> record
	tokenIndex  map[string]string                    // sha256(emailToken) -> "wsID:domain"
	cloudMode   bool
	tokenTTL    time.Duration
	verifiedTTL time.Duration
}

// WithStore attaches durable PostgreSQL persistence for domain verification challenges.
func (s *DomainVerifierService) WithStore(store DomainVerificationStore) *DomainVerifierService {
	if s != nil {
		s.store = store
	}
	return s
}

func hashDomainToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

// NewDomainVerifierService initializes the domain verifier service.
func NewDomainVerifierService(resolver DNSResolver, cloudMode bool) *DomainVerifierService {
	if resolver == nil {
		resolver = NewDefaultDNSResolver()
	}
	return &DomainVerifierService{
		dnsResolver: resolver,
		records:     make(map[string]*DomainVerificationRecord),
		tokenIndex:  make(map[string]string),
		cloudMode:   cloudMode,
		tokenTTL:    DefaultDomainTokenTTL,
		verifiedTTL: DefaultDomainVerifiedTTL,
	}
}

// NormalizeDomain cleans up raw domains, stripping protocols, ports, and whitespace,
// then applying Unicode NFKC and IDNA Punycode normalization.
func NormalizeDomain(raw string) string {
	d := strings.TrimSpace(strings.ToLower(raw))
	// Strip null bytes and control characters
	if idx := strings.IndexByte(d, 0); idx != -1 {
		d = d[:idx]
	}
	if strings.Contains(d, "://") {
		if u, err := url.Parse(d); err == nil && u.Host != "" {
			d = u.Host
		}
	}
	// Strip port if present
	if host, _, err := net.SplitHostPort(d); err == nil {
		d = host
	}
	// Strip paths if user typed domain.com/something
	if idx := strings.Index(d, "/"); idx != -1 {
		d = d[:idx]
	}
	return models.NormalizeDomainName(d)
}

func (s *DomainVerifierService) recordKey(wsID uuid.UUID, domain string) string {
	return fmt.Sprintf("%s:%s", wsID.String(), domain)
}

// RequestVerification initiates a new verification challenge for a domain.
func (s *DomainVerifierService) RequestVerification(
	ctx context.Context,
	wsID uuid.UUID,
	rawDomain string,
	contactEmail string,
) (*DomainVerificationRecord, error) {
	domain := NormalizeDomain(rawDomain)
	if domain == "" || (!strings.Contains(domain, ".") && domain != "localhost") {
		return nil, ErrInvalidDomain
	}

	email := strings.TrimSpace(strings.ToLower(contactEmail))
	if email == "" || !strings.Contains(email, "@") {
		return nil, ErrInvalidContactEmail
	}

	// In cloud mode, require contact email to match the domain
	if s.cloudMode {
		emailDomain := email[strings.LastIndex(email, "@")+1:]
		if emailDomain != domain && !strings.HasSuffix(emailDomain, "."+domain) {
			return nil, ErrDomainMismatch
		}
	}

	// Generate two independent 24-byte secrets:
	// - emailToken is delivered out-of-band via email confirmation links and never exposed in JSON.
	// - txtToken is placed in the DNS TXT challenge response for VerifyDNS only.
	emailBytes := make([]byte, 24)
	if _, err := rand.Read(emailBytes); err != nil {
		return nil, fmt.Errorf("failed generating verification email token: %w", err)
	}
	txtBytes := make([]byte, 24)
	if _, err := rand.Read(txtBytes); err != nil {
		return nil, fmt.Errorf("failed generating DNS TXT token: %w", err)
	}
	token := hex.EncodeToString(emailBytes)
	txtToken := hex.EncodeToString(txtBytes)
	tokenHash := hashDomainToken(token)

	now := time.Now().UTC()
	record := &DomainVerificationRecord{
		Domain:            domain,
		WorkspaceID:       wsID,
		Verified:          false,
		VerifiedByEmail:   email,
		Token:             token,
		TXTRecordExpected: TXTRecordPrefix + txtToken,
		TXTRecordHost:     fmt.Sprintf("_scandrix-challenge.%s", domain),
		ExpiresAt:         now.Add(s.tokenTTL),
	}

	if s.store != nil {
		if err := s.store.SaveSSODomainChallenge(ctx, wsID, domain, email, tokenHash, record.TXTRecordHost, record.TXTRecordExpected, record.ExpiresAt); err != nil {
			return nil, fmt.Errorf("failed persisting domain verification challenge: %w", err)
		}
	}

	key := s.recordKey(wsID, domain)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.records[key] = record
	if !record.Verified {
		s.tokenIndex[tokenHash] = key
	}

	return record, nil
}

// VerifyDNS attempts to verify domain ownership by checking DNS TXT records.
func (s *DomainVerifierService) VerifyDNS(
	ctx context.Context,
	wsID uuid.UUID,
	rawDomain string,
) (*DomainVerificationRecord, error) {
	domain := NormalizeDomain(rawDomain)
	key := s.recordKey(wsID, domain)

	s.mu.RLock()
	record, exists := s.records[key]
	s.mu.RUnlock()

	if (!exists || record == nil) && s.store != nil {
		verified, byEmail, vAt, txtHost, txtExp, expAt, found, sErr := s.store.GetSSODomainVerification(ctx, wsID, domain)
		if sErr == nil && found {
			record = &DomainVerificationRecord{
				Domain:            domain,
				WorkspaceID:       wsID,
				Verified:          verified,
				VerifiedByEmail:   byEmail,
				VerifiedAt:        vAt,
				TXTRecordHost:     txtHost,
				TXTRecordExpected: txtExp,
				ExpiresAt:         expAt,
			}
			exists = true
		}
	}

	if !exists || record == nil {
		return nil, ErrTokenNotFoundOrExpired
	}

	if record.Verified {
		return record, nil
	}

	if time.Now().UTC().After(record.ExpiresAt) {
		return nil, ErrTokenNotFoundOrExpired
	}

	// Check both `_scandrix-challenge.<domain>` and `<domain>` root
	hostsToProbe := []string{
		record.TXTRecordHost,
		domain,
	}

	expectedVal := record.TXTRecordExpected
	verified := false

	for _, host := range hostsToProbe {
		records, err := s.dnsResolver.LookupTXT(ctx, host)
		if err != nil {
			continue
		}
		for _, txt := range records {
			if normalizeTXTValue(txt) == expectedVal {
				verified = true
				break
			}
		}
		if verified {
			break
		}
	}

	if !verified {
		return nil, ErrDNSTXTRecordNotFound
	}

	now := time.Now().UTC()
	expAt := now.Add(s.verifiedTTL)
	if s.store != nil {
		if err := s.store.MarkSSODomainVerifiedByDNS(ctx, wsID, domain, now, expAt); err != nil {
			return nil, fmt.Errorf("failed saving DNS verification state: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	oldHash := ""
	if record.Token != "" {
		oldHash = hashDomainToken(record.Token)
	}
	record.Verified = true
	record.VerifiedAt = &now
	record.ExpiresAt = expAt
	if oldHash != "" {
		delete(s.tokenIndex, oldHash)
	}
	s.records[key] = record

	return record, nil
}

// normalizeTXTValue canonicalises a TXT record value before comparison.
//
// Real DNS providers return TXT values inconsistently: some include the
// surrounding double quotes that appear in the zone file, some split long
// values into multiple quoted strings, and some pad with whitespace. Comparing
// the raw string therefore fails for correct configurations.
//
// This mattered only once the auto-approval bypass was removed: VerifyDNS used
// to return early on an already-verified record and never perform the lookup at
// all, so this defect was completely masked. With ownership now genuinely
// checked, an unquoted zone entry verified while an equivalently quoted one did
// not (AUDIT_REMEDIATION.md F-11).
func normalizeTXTValue(raw string) string {
	v := strings.TrimSpace(raw)
	// Strip a matched pair of surrounding double quotes.
	if len(v) >= 2 && strings.HasPrefix(v, `"`) && strings.HasSuffix(v, `"`) {
		v = v[1 : len(v)-1]
	}
	// A multi-string TXT value arrives concatenated; take the segment that
	// carries our prefix so `"aaa" "scandrix-domain-verification=<tok>"` matches.
	if idx := strings.Index(v, TXTRecordPrefix); idx >= 0 {
		v = v[idx:]
		// Cut at the closing quote of the embedded string, if present.
		if end := strings.Index(v[1:], `"`); end >= 0 {
			v = v[:end+1]
		}
	}
	return strings.TrimSpace(v)
}

// ConfirmToken verifies domain ownership via the out-of-band emailed confirmation token
// scoped strictly to wsID. Presenting a DNS TXT challenge string will never match.
func (s *DomainVerifierService) ConfirmToken(
	ctx context.Context,
	wsID uuid.UUID,
	token string,
) (*DomainVerificationRecord, error) {
	token = strings.TrimSpace(token)
	if wsID == uuid.Nil || token == "" {
		return nil, ErrTokenNotFoundOrExpired
	}
	tokenHash := hashDomainToken(token)
	now := time.Now().UTC()
	expAt := now.Add(s.verifiedTTL)

	if s.store != nil {
		dom, byEmail, matched, err := s.store.ConfirmSSODomainTokenHash(ctx, wsID, tokenHash, now, expAt)
		if err != nil {
			return nil, fmt.Errorf("failed confirming domain verification token: %w", err)
		}
		if !matched {
			return nil, ErrTokenNotFoundOrExpired
		}
		rec := &DomainVerificationRecord{
			Domain:          dom,
			WorkspaceID:     wsID,
			Verified:        true,
			VerifiedByEmail: byEmail,
			VerifiedAt:      &now,
			ExpiresAt:       expAt,
		}
		s.mu.Lock()
		s.records[s.recordKey(wsID, dom)] = rec
		delete(s.tokenIndex, tokenHash)
		s.mu.Unlock()
		return rec, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	key, exists := s.tokenIndex[tokenHash]
	if !exists {
		return nil, ErrTokenNotFoundOrExpired
	}

	record, found := s.records[key]
	if !found || record == nil || record.WorkspaceID != wsID || now.After(record.ExpiresAt) {
		if !found || record == nil || now.After(record.ExpiresAt) {
			delete(s.tokenIndex, tokenHash)
		}
		return nil, ErrTokenNotFoundOrExpired
	}

	record.Verified = true
	record.VerifiedAt = &now
	record.ExpiresAt = expAt
	delete(s.tokenIndex, tokenHash)

	return record, nil
}

// GetDomainStatus returns the verification record for a given workspace and domain.
func (s *DomainVerifierService) GetDomainStatus(
	ctx context.Context,
	wsID uuid.UUID,
	rawDomain string,
) (*DomainVerificationRecord, error) {
	domain := NormalizeDomain(rawDomain)
	if wsID == uuid.Nil || domain == "" {
		return nil, nil
	}
	key := s.recordKey(wsID, domain)

	if s.store != nil {
		verified, byEmail, vAt, txtHost, txtExp, expAt, found, err := s.store.GetSSODomainVerification(ctx, wsID, domain)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, nil
		}
		if verified && time.Now().UTC().After(expAt) {
			return nil, nil
		}
		return &DomainVerificationRecord{
			Domain:            domain,
			WorkspaceID:       wsID,
			Verified:          verified,
			VerifiedByEmail:   byEmail,
			VerifiedAt:        vAt,
			TXTRecordHost:     txtHost,
			TXTRecordExpected: txtExp,
			ExpiresAt:         expAt,
		}, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	record, exists := s.records[key]
	if !exists || record == nil {
		return nil, nil
	}

	if record.Verified && time.Now().UTC().After(record.ExpiresAt) {
		return nil, nil // expired verified state
	}

	return record, nil
}

// IsDomainVerified returns true if the domain is actively verified for the workspace.
func (s *DomainVerifierService) IsDomainVerified(
	ctx context.Context,
	wsID uuid.UUID,
	rawDomain string,
) bool {
	record, err := s.GetDomainStatus(ctx, wsID, rawDomain)
	if err != nil || record == nil {
		return false
	}
	return record.Verified
}
