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

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/crypto"
)

// ErrEncryptionKeyNotConfigured indicates that no BYOK encryption master key is set.
var ErrEncryptionKeyNotConfigured = errors.New("SCANDRIX_ENCRYPTION_KEY (or master encryption key) must be configured")

var (
	ephemeralDevKeyOnce sync.Once
	ephemeralDevKey     []byte

	defaultRouterMu sync.RWMutex
	defaultRouter   *kms.TenantKMSRouter
)

// SetTenantKMSRouter registers the process-wide TenantKMSRouter used by workspace-scoped
// BYOK helpers when callers do not pass an explicit router instance.
func SetTenantKMSRouter(r *kms.TenantKMSRouter) {
	defaultRouterMu.Lock()
	defer defaultRouterMu.Unlock()
	defaultRouter = r
}

// GetTenantKMSRouter returns the registered default TenantKMSRouter, if configured.
func GetTenantKMSRouter() *kms.TenantKMSRouter {
	defaultRouterMu.RLock()
	defer defaultRouterMu.RUnlock()
	return defaultRouter
}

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

// CanonicalMasterKeyEnvOrder is the single authoritative lookup precedence shared by
// BYOK encryption, legacy org-param decryption, and TenantKMSRouter fallback.
var CanonicalMasterKeyEnvOrder = []string{
	"KMS_MASTER_KEY",
	"SCANDRIX_MASTER_ENCRYPTION_KEY",
	"SCANDRIX_ENCRYPTION_KEY",
	"INTEGRATION_ENCRYPTION_KEY",
	"DATABASE_ENCRYPTION_KEY",
	"APP_ENCRYPTION_KEY",
}

var masterKeyConflictWarnOnce sync.Once

// ResolveEncryptionKey resolves the 32-byte AES key from environment variables.
// Fails closed whenever no master key is configured unless running locally in
// development/test with ALLOW_INSECURE_DEV_KEYS=true (in which case a process-random
// ephemeral key is used instead of a hardcoded literal).
func ResolveEncryptionKey() ([]byte, error) {
	var (
		selectedName string
		selectedVal  string
		distinct     = make(map[string]string)
	)
	for _, envName := range CanonicalMasterKeyEnvOrder {
		if keyStr := strings.TrimSpace(os.Getenv(envName)); keyStr != "" {
			if selectedVal == "" {
				selectedName = envName
				selectedVal = keyStr
			}
			distinct[envName] = keyStr
		}
	}
	if selectedVal != "" {
		if len(distinct) > 1 {
			hasMismatch := false
			for _, v := range distinct {
				if v != selectedVal {
					hasMismatch = true
					break
				}
			}
			if hasMismatch {
				masterKeyConflictWarnOnce.Do(func() {
					slog.Warn("Multiple distinct master encryption env vars are set; using canonical precedence",
						"selected_env", selectedName)
				})
			}
		}
		hash := sha256.Sum256([]byte(selectedVal))
		return hash[:], nil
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

func resolveTenantRouter(router *kms.TenantKMSRouter) (*kms.TenantKMSRouter, error) {
	if router != nil {
		return router, nil
	}
	if def := GetTenantKMSRouter(); def != nil {
		return def, nil
	}
	k, err := ResolveEncryptionKey()
	if err != nil {
		return nil, err
	}
	staticKMS, err := kms.NewStaticKeyKMS(k, kms.PlatformFallbackKeyID)
	if err != nil {
		return nil, err
	}
	return kms.NewTenantKMSRouter(nil, staticKMS, nil), nil
}

// EncryptKeyForWorkspace encrypts a sensitive API key or BYOK secret via TenantKMSRouter,
// preferring the workspace's active CMEK binding or falling back to platform KMS_MASTER_KEY,
// with workspace_id + PurposeBYOKSecret bound into AES-GCM AAD.
func EncryptKeyForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if wsID == uuid.Nil {
		return "", errors.New("workspace ID is required for workspace BYOK encryption")
	}
	r, err := resolveTenantRouter(router)
	if err != nil {
		return "", err
	}
	return kms.EncryptWithTenantKMS(ctx, r, wsID, kms.PurposeBYOKSecret, plaintext)
}

// DecryptKeyForWorkspace decrypts a stored BYOK secret for wsID.
// AAD-bound tenant_kms_v1 envelopes fail closed on CMK revocation, corruption, or workspace mismatch
// without downgrading to legacy formats. Legacy envelopes and base64 AES-GCM ciphertexts are supported
// via the read-only legacy adapter.
func DecryptKeyForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, ciphertext string) (string, error) {
	trimmed := strings.TrimSpace(ciphertext)
	if trimmed == "" {
		return "", nil
	}
	if kms.IsTenantKMSEnvelope(trimmed) {
		if wsID == uuid.Nil {
			return "", errors.New("workspace ID is required to decrypt tenant_kms_v1 BYOK secret")
		}
		r, err := resolveTenantRouter(router)
		if err != nil {
			return "", err
		}
		return kms.DecryptWithTenantKMS(ctx, r, wsID, kms.PurposeBYOKSecret, trimmed)
	}
	return DecryptKey(trimmed)
}

// DecryptKey decrypts ciphertext into plaintext for immediate local execution.
// Supports both 2-tier KMS envelope JSON (NIST SP 800-57) and AES-256-GCM base64 ciphertext.
func DecryptKey(ciphertext string) (string, error) {
	if ciphertext == "" {
		return "", nil
	}
	trimmed := strings.TrimSpace(ciphertext)
	if kms.IsTenantKMSEnvelope(trimmed) {
		return "", errors.New("tenant_kms_v1 BYOK secret requires workspace ID and TenantKMSRouter")
	}
	k, err := ResolveEncryptionKey()
	if err != nil {
		return "", err
	}
	// 1. Check for legacy 2-tier KMS Envelope JSON
	if strings.HasPrefix(trimmed, "{") {
		if engine, err := getKMSEnvelopeEngine(); err == nil && engine != nil {
			if dec, err := engine.DecryptString(context.Background(), trimmed); err == nil && dec != "" {
				return dec, nil
			}
		}
	}
	// 2. Standard AES-256-GCM base64 (primary key first, then decrypt-only legacy fallback across configured master keys).
	decrypted, err := crypto.DecryptStringAESGCM(k, ciphertext)
	if err == nil {
		return decrypted, nil
	}
	tried := map[string]struct{}{string(k): {}}
	for _, envName := range CanonicalMasterKeyEnvOrder {
		val := strings.TrimSpace(os.Getenv(envName))
		if val == "" {
			continue
		}
		sum := sha256.Sum256([]byte(val))
		if _, seen := tried[string(sum[:])]; seen {
			continue
		}
		tried[string(sum[:])] = struct{}{}
		if altPlain, altErr := crypto.DecryptStringAESGCM(sum[:], ciphertext); altErr == nil {
			slog.Warn("legacy_byok_decrypted_with_secondary_master_key", "env", envName)
			return altPlain, nil
		}
	}
	return "", err
}
