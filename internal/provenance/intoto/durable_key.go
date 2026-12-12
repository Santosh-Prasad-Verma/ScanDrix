package intoto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ParseEd25519PrivateKey decodes a durable Ed25519 signing key encoded as base64 (64B key or 32B seed)
// or 64-char hex seed.
func ParseEd25519PrivateKey(raw string) (ed25519.PrivateKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("provenance signing key is empty")
	}

	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		switch len(decoded) {
		case ed25519.PrivateKeySize:
			return ed25519.PrivateKey(decoded), nil
		case ed25519.SeedSize:
			return ed25519.NewKeyFromSeed(decoded), nil
		}
	}
	if decoded, err := hex.DecodeString(trimmed); err == nil {
		switch len(decoded) {
		case ed25519.PrivateKeySize:
			return ed25519.PrivateKey(decoded), nil
		case ed25519.SeedSize:
			return ed25519.NewKeyFromSeed(decoded), nil
		}
	}
	return nil, errors.New("PROVENANCE_SIGNING_KEY must be base64 or hex encoded Ed25519 seed/private key")
}

// ValidateDurableSigningConfig fails loudly in production or staging when no durable
// PROVENANCE_SIGNING_KEY is configured, eliminating silent ephemeral key rotation across pod restarts.
func ValidateDurableSigningConfig(env string) error {
	cleanEnv := strings.ToLower(strings.TrimSpace(env))
	isStrict := cleanEnv == "production" || cleanEnv == "prod" || cleanEnv == "staging" || cleanEnv == "stage"

	raw := strings.TrimSpace(os.Getenv("PROVENANCE_SIGNING_KEY"))
	if raw == "" {
		if isStrict {
			return errors.New("PROVENANCE_SIGNING_KEY must be configured in production/staging so DSSE attestations remain verifiable across restarts")
		}
		return nil
	}
	if _, err := ParseEd25519PrivateKey(raw); err != nil {
		return fmt.Errorf("invalid PROVENANCE_SIGNING_KEY: %w", err)
	}
	return nil
}

// NewProvenanceAttestorStrictFromEnv constructs an Ed25519 ProvenanceAttestor that refuses
// ephemeral keys in production/staging and uses durable deterministic key IDs derived from public key SHA-256.
func NewProvenanceAttestorStrictFromEnv(env string) (*ProvenanceAttestor, error) {
	if err := ValidateDurableSigningConfig(env); err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(os.Getenv("PROVENANCE_SIGNING_KEY"))
	if raw == "" {
		// Non-prod fallback
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(pub)
		return &ProvenanceAttestor{
			keyID:   "scandrix-dev-" + hex.EncodeToString(sum[:6]),
			privKey: priv,
			pubKey:  pub,
		}, nil
	}
	priv, err := ParseEd25519PrivateKey(raw)
	if err != nil {
		return nil, err
	}
	pub := priv.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	return &ProvenanceAttestor{
		keyID:   "scandrix-prod-" + hex.EncodeToString(sum[:8]),
		privKey: priv,
		pubKey:  pub,
	}, nil
}

// PublicKey exposes the Ed25519 public verification key for JWKS/verification distribution.
func (a *ProvenanceAttestor) PublicKey() ed25519.PublicKey {
	if a == nil {
		return nil
	}
	return a.pubKey
}

// AttestGenericStatement wraps an arbitrary subject+predicate payload in an in-toto v1 statement
// and returns a signed DSSE envelope using the attestor's Ed25519 key.
func (a *ProvenanceAttestor) AttestGenericStatement(subjects []ResourceDescriptor, predicateType string, predicate any) (*DSSEEnvelope, error) {
	if a == nil {
		return nil, errors.New("provenance attestor is nil")
	}
	stmt := GenericInTotoStatement{
		Type:          StatementTypeV1,
		Subject:       subjects,
		PredicateType: predicateType,
		Predicate:     predicate,
	}
	return a.signStatement(stmt)
}
