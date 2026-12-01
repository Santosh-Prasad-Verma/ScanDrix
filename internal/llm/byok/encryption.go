// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package byok

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/crypto"
)

// ErrEncryptionKeyNotConfigured indicates that no BYOK encryption master key is set.
var ErrEncryptionKeyNotConfigured = errors.New("SCANDRIX_ENCRYPTION_KEY (or master encryption key) must be configured")

var (
	ephemeralDevKeyOnce sync.Once
	ephemeralDevKey     []byte
)

func detectRuntimeEnv() string {
	candidates := []string{
		strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("GO_ENV"))),
	}
	for _, c := range candidates {
		if c == "production" || c == "prod" {
			return "production"
		}
	}
	for _, c := range candidates {
		if c == "staging" || c == "stage" {
			return "staging"
		}
	}
	for _, c := range candidates {
		if c != "" {
			return c
		}
	}
	return ""
}

// ResolveEncryptionKey resolves the 32-byte AES key from environment variables.
// Fails closed whenever no master key is configured unless running locally in
// development/test with ALLOW_INSECURE_DEV_KEYS=true (in which case a process-random
// ephemeral key is used instead of a hardcoded literal).
func ResolveEncryptionKey() ([]byte, error) {
	for _, envName := range []string{
		"SCANDRIX_ENCRYPTION_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"DATABASE_ENCRYPTION_KEY",
		"INTEGRATION_ENCRYPTION_KEY",
		"KMS_MASTER_KEY",
	} {
		if keyStr := strings.TrimSpace(os.Getenv(envName)); keyStr != "" {
			hash := sha256.Sum256([]byte(keyStr))
			return hash[:], nil
		}
	}

	env := detectRuntimeEnv()
	allowInsecureDev := strings.EqualFold(strings.TrimSpace(os.Getenv("ALLOW_INSECURE_DEV_KEYS")), "true")
	if allowInsecureDev && (env == "development" || env == "test") {
		ephemeralDevKeyOnce.Do(func() {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				panic("failed generating ephemeral dev BYOK key: " + err.Error())
			}
			ephemeralDevKey = buf
			slog.Warn("SCANDRIX_ENCRYPTION_KEY not set — ALLOW_INSECURE_DEV_KEYS=true enabled; generated ephemeral per-process dev key")
		})
		return ephemeralDevKey, nil
	}

	return nil, ErrEncryptionKeyNotConfigured
}

// ValidateEncryptionConfig ensures a BYOK encryption key is available for the active runtime.
func ValidateEncryptionConfig() error {
	_, err := ResolveEncryptionKey()
	return err
}

func getKMSEnvelopeEngine() (*kms.KMSEnvelopeEngine, error) {
	k, err := ResolveEncryptionKey()
	if err != nil {
		return nil, err
	}
	staticKMS, err := kms.NewStaticKeyKMS(k, "scandrix-byok-master-key")
	if err != nil {
		return nil, err
	}
	return kms.NewKMSEnvelopeEngine(staticKMS), nil
}

// GetEncryptionKey resolves the active 32-byte AES key or returns nil if unconfigured.
func GetEncryptionKey() []byte {
	k, err := ResolveEncryptionKey()
	if err != nil {
		return nil
	}
	return k
}

// EncryptKey encrypts a sensitive API key or secret for persistent storage.
func EncryptKey(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	k, err := ResolveEncryptionKey()
	if err != nil {
		return "", err
	}
	return crypto.EncryptStringAESGCM(k, plaintext)
}

// EncryptKeyEnvelope encrypts a sensitive key using 2-tier KMS envelope encryption with ephemeral DEKs.
func EncryptKeyEnvelope(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	engine, err := getKMSEnvelopeEngine()
	if err != nil {
		return "", err
	}
	return engine.EncryptString(context.Background(), "scandrix-byok-master-key", plaintext)
}

// DecryptKey decrypts ciphertext into plaintext for immediate local execution.
// Supports both 2-tier KMS envelope JSON (NIST SP 800-57) and AES-256-GCM base64 ciphertext.
func DecryptKey(ciphertext string) (string, error) {
	if ciphertext == "" {
		return "", nil
	}
	k, err := ResolveEncryptionKey()
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(ciphertext)
	// 1. Check for 2-tier KMS Envelope JSON
	if strings.HasPrefix(trimmed, "{") {
		if engine, err := getKMSEnvelopeEngine(); err == nil && engine != nil {
			if dec, err := engine.DecryptString(context.Background(), trimmed); err == nil && dec != "" {
				return dec, nil
			}
		}
	}
	// 2. Standard AES-256-GCM base64
	decrypted, err := crypto.DecryptStringAESGCM(k, ciphertext)
	if err != nil {
		// Fallback: return as-is if raw unencrypted key was passed (e.g. from env)
		return ciphertext, nil
	}
	return decrypted, nil
}
