package database

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/crypto"
)

// ErrEncryptionKeyNotConfigured indicates that no integration master encryption key
// was provided via environment variables.
var ErrEncryptionKeyNotConfigured = errors.New("integration encryption key not configured: set INTEGRATION_ENCRYPTION_KEY, KMS_MASTER_KEY, or SCANDRIX_ENCRYPTION_KEY")

var (
	ephemeralIntegrationKeyOnce sync.Once
	ephemeralIntegrationKey     [32]byte
)

func detectDatabaseRuntimeEnv() string {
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

func resolveMasterIntegrationKey(allowDevOverride bool) ([32]byte, error) {
	// Keep precedence aligned with kms.NewFallbackMasterKeyFromEnv and byok.CanonicalMasterKeyEnvOrder
	// so API, worker, webhooks, and lazy repository fallbacks derive the same platform master key.
	for _, envName := range []string{
		"KMS_MASTER_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"SCANDRIX_ENCRYPTION_KEY",
		"INTEGRATION_ENCRYPTION_KEY",
		"DATABASE_ENCRYPTION_KEY",
		"APP_ENCRYPTION_KEY",
	} {
		if raw := strings.TrimSpace(os.Getenv(envName)); raw != "" {
			return sha256.Sum256([]byte(raw)), nil
		}
	}

	env := detectDatabaseRuntimeEnv()
	allowInsecureDev := strings.EqualFold(strings.TrimSpace(os.Getenv("ALLOW_INSECURE_DEV_KEYS")), "true")
	if allowDevOverride && allowInsecureDev && (env == "development" || env == "test") {
		ephemeralIntegrationKeyOnce.Do(func() {
			if _, err := rand.Read(ephemeralIntegrationKey[:]); err != nil {
				panic("failed generating ephemeral integration dev key: " + err.Error())
			}
			slog.Warn("INTEGRATION_ENCRYPTION_KEY not set — ALLOW_INSECURE_DEV_KEYS=true enabled; generated ephemeral per-process dev key")
		})
		return ephemeralIntegrationKey, nil
	}

	return [32]byte{}, ErrEncryptionKeyNotConfigured
}

// ValidateIntegrationEncryptionConfig returns an error unless an explicit master
// integration encryption key is configured in the environment.
func ValidateIntegrationEncryptionConfig() error {
	_, err := resolveMasterIntegrationKey(false)
	return err
}

// ValidateStartupEncryption fails startup loudly unless a real integration encryption
// key is configured (or isDevEnv && ALLOW_INSECURE_DEV_KEYS=true).
func ValidateStartupEncryption(isDevEnv bool) error {
	_, err := resolveMasterIntegrationKey(isDevEnv)
	return err
}

func newPlatformFallbackKMS(allowDevOverride bool) kms.MasterKeyProvider {
	masterKey, err := resolveMasterIntegrationKey(allowDevOverride)
	if err != nil {
		return nil
	}
	staticKMS, err := kms.NewStaticKeyKMS(masterKey[:], kms.PlatformFallbackKeyID)
	if err != nil {
		return nil
	}
	return staticKMS
}

func currentKMSEnvelopeEngine(allowDevOverride bool) *kms.KMSEnvelopeEngine {
	masterKey, err := resolveMasterIntegrationKey(allowDevOverride)
	if err != nil {
		return nil
	}
	staticKMS, err := kms.NewStaticKeyKMS(masterKey[:], "scandrix-db-master-key")
	if err != nil {
		return nil
	}
	return kms.NewKMSEnvelopeEngine(staticKMS)
}

// Repository provides clean-room, parameterized database operations adhering to Master Rule 5.3.
type Repository struct {
	client    *Client
	cache     *cache.Client
	kmsMu     sync.Mutex
	kmsRouter *kms.TenantKMSRouter
}

// SetTenantKMSRouter attaches a shared multi-tenant CMEK router for all repository secret operations.
func (r *Repository) SetTenantKMSRouter(router *kms.TenantKMSRouter) {
	if r == nil {
		return
	}
	r.kmsMu.Lock()
	r.kmsRouter = router
	r.kmsMu.Unlock()
}

// TenantKMSRouter returns the repository's configured TenantKMSRouter, lazily initializing
// one backed by PgKMSBindingStore + platform fallback + cloud KMS providers when unset.
func (r *Repository) TenantKMSRouter() *kms.TenantKMSRouter {
	if r == nil {
		return kms.NewTenantKMSRouter(nil, newPlatformFallbackKMS(true), kms.NewCloudProviderFromEnv)
	}
	r.kmsMu.Lock()
	defer r.kmsMu.Unlock()
	if r.kmsRouter != nil {
		return r.kmsRouter
	}
	var store kms.BindingStore
	if r.client != nil && r.client.Pool != nil {
		store = NewPgKMSBindingStore(r.client)
	}
	r.kmsRouter = kms.NewTenantKMSRouter(store, newPlatformFallbackKMS(true), kms.NewCloudProviderFromEnv)
	return r.kmsRouter
}

// NewRepository initializes a new data access layer.
func NewRepository(client *Client) *Repository {
	return &Repository{client: client}
}

// SetCacheClient attaches a Redis cache client for hot read caching and invalidation.
func (r *Repository) SetCacheClient(c *cache.Client) {
	if r != nil {
		r.cache = c
	}
}

// CacheClient returns the configured Redis cache client if present.
func (r *Repository) CacheClient() *cache.Client {
	if r == nil {
		return nil
	}
	return r.cache
}

func wsCacheKey(wsID uuid.UUID, suffix string) string {
	if wsID == uuid.Nil {
		return ""
	}
	return "scandrix:v1:ws:" + wsID.String() + ":" + suffix
}

func userCacheKey(userID uuid.UUID, suffix string) string {
	if userID == uuid.Nil {
		return ""
	}
	return "scandrix:v1:user:" + userID.String() + ":" + suffix
}

// InvalidateWorkspaceCache removes cached entries under a workspace namespace.
func (r *Repository) InvalidateWorkspaceCache(ctx context.Context, wsID uuid.UUID, suffixes ...string) {
	if r == nil || r.cache == nil || wsID == uuid.Nil || len(suffixes) == 0 {
		return
	}
	keys := make([]string, 0, len(suffixes))
	for _, s := range suffixes {
		if k := wsCacheKey(wsID, s); k != "" {
			keys = append(keys, k)
		}
	}
	_ = r.cache.Delete(ctx, keys...)
}

// FlushWorkspaceCache deletes known workspace keys and scans Redis for any remaining
// `scandrix:v1:ws:<wsID>:*` keys during repository uninstall or tenant purge.
func (r *Repository) FlushWorkspaceCache(ctx context.Context, wsID uuid.UUID) {
	if r == nil || r.cache == nil || wsID == uuid.Nil {
		return
	}
	r.InvalidateWorkspaceCache(ctx, wsID,
		"tracked_repos", "repo_count", "checklist", "analytics:overview",
		"integrations_view", "plan_details",
	)
	rdb := r.cache.Raw()
	if rdb == nil {
		return
	}
	pattern := "scandrix:v1:ws:" + wsID.String() + ":*"
	var cursor uint64
	for {
		keys, nextCursor, err := rdb.Scan(ctx, cursor, pattern, 200).Result()
		if err != nil {
			break
		}
		if len(keys) > 0 {
			_ = rdb.Del(ctx, keys...).Err()
		}
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}
}

// InvalidateUserCache removes cached entries under a user namespace.
func (r *Repository) InvalidateUserCache(ctx context.Context, userID uuid.UUID, suffixes ...string) {
	if r == nil || r.cache == nil || userID == uuid.Nil || len(suffixes) == 0 {
		return
	}
	keys := make([]string, 0, len(suffixes))
	for _, s := range suffixes {
		if k := userCacheKey(userID, s); k != "" {
			keys = append(keys, k)
		}
	}
	_ = r.cache.Delete(ctx, keys...)
}

// Ping checks the underlying database connection pool health.
func (r *Repository) Ping(ctx context.Context) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("repository database client is uninitialized")
	}
	return r.client.Ping(ctx)
}

// Client returns the underlying database client connection.
func (r *Repository) Client() *Client {
	if r == nil {
		return nil
	}
	return r.client
}

func encryptStoredSecretWithRouter(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, purpose, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if router == nil {
		fallback := newPlatformFallbackKMS(true)
		if fallback == nil {
			return "", ErrEncryptionKeyNotConfigured
		}
		router = kms.NewTenantKMSRouter(nil, fallback, nil)
	}
	return kms.EncryptWithTenantKMS(ctx, router, wsID, purpose, plaintext)
}

func (r *Repository) encryptStoredSecret(ctx context.Context, wsID uuid.UUID, purpose, plaintext string) (string, error) {
	return encryptStoredSecretWithRouter(ctx, r.TenantKMSRouter(), wsID, purpose, plaintext)
}

func decryptStoredSecretStrictWithRouter(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, purpose, cipherText string) (string, error) {
	if cipherText == "" {
		return "", nil
	}
	// AAD-bound tenant_kms_v1 envelopes fail closed on CMK revocation, corruption,
	// or workspace/purpose mismatch — never downgrading to legacy master-key paths.
	if kms.IsTenantKMSEnvelope(cipherText) {
		if router == nil {
			router = kms.NewTenantKMSRouter(nil, newPlatformFallbackKMS(true), nil)
		}
		return kms.DecryptWithTenantKMS(ctx, router, wsID, purpose, cipherText)
	}
	// Read-only legacy decryption adapter
	masterKey, err := resolveMasterIntegrationKey(true)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.TrimSpace(cipherText), "{") {
		if engine := currentKMSEnvelopeEngine(true); engine != nil {
			if dec, decErr := engine.DecryptString(ctx, cipherText); decErr == nil && dec != "" {
				return dec, nil
			}
		}
	}
	if tenantKey, kErr := deriveTenantIntegrationKeyStrict(wsID); kErr == nil {
		if dec, decErr := crypto.DecryptStringAESGCM(tenantKey, cipherText); decErr == nil && dec != "" {
			return dec, nil
		}
	}
	if dec, decErr := crypto.DecryptStringAESGCM(masterKey[:], cipherText); decErr == nil && dec != "" {
		return dec, nil
	}
	return "", errors.New("ciphertext could not be decrypted")
}

func (r *Repository) decryptStoredSecretStrict(ctx context.Context, wsID uuid.UUID, purpose, cipherText string) (string, error) {
	return decryptStoredSecretStrictWithRouter(ctx, r.TenantKMSRouter(), wsID, purpose, cipherText)
}

func encryptRepoStoredSecretWithRouter(ctx context.Context, router *kms.TenantKMSRouter, wsID, repoID uuid.UUID, purpose, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if router == nil {
		fallback := newPlatformFallbackKMS(true)
		if fallback == nil {
			return "", ErrEncryptionKeyNotConfigured
		}
		router = kms.NewTenantKMSRouter(nil, fallback, nil)
	}
	return kms.EncryptRepoSecretWithTenantKMS(ctx, router, wsID, repoID, purpose, plaintext)
}

func (r *Repository) encryptRepoStoredSecret(ctx context.Context, wsID, repoID uuid.UUID, purpose, plaintext string) (string, error) {
	return encryptRepoStoredSecretWithRouter(ctx, r.TenantKMSRouter(), wsID, repoID, purpose, plaintext)
}

func decryptRepoStoredSecretStrictWithRouter(ctx context.Context, router *kms.TenantKMSRouter, wsID, repoID uuid.UUID, purpose, cipherText string) (string, error) {
	if cipherText == "" {
		return "", nil
	}
	if router == nil {
		router = kms.NewTenantKMSRouter(nil, newPlatformFallbackKMS(true), nil)
	}
	return kms.DecryptRepoSecretWithTenantKMS(ctx, router, wsID, repoID, purpose, cipherText)
}

func (r *Repository) decryptRepoStoredSecretStrict(ctx context.Context, wsID, repoID uuid.UUID, purpose, cipherText string) (string, error) {
	return decryptRepoStoredSecretStrictWithRouter(ctx, r.TenantKMSRouter(), wsID, repoID, purpose, cipherText)
}

func decryptStoredSecretForPurposeWithRouter(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, purpose, cipherText string) string {
	if cipherText == "" {
		return ""
	}
	dec, err := decryptStoredSecretStrictWithRouter(ctx, router, wsID, purpose, cipherText)
	if err == nil {
		return dec
	}
	// Never return encrypted envelope JSON or legacy AES-GCM ciphertext as plaintext on failure.
	trimmed := strings.TrimSpace(cipherText)
	looksEncrypted := kms.IsTenantKMSEnvelope(cipherText) || strings.HasPrefix(trimmed, "{")
	if !looksEncrypted {
		if raw, bErr := base64.StdEncoding.DecodeString(trimmed); bErr == nil && len(raw) >= 28 {
			looksEncrypted = true
		}
	}
	if looksEncrypted {
		slog.WarnContext(ctx, "Stored secret decryption failed; withholding ciphertext",
			"workspace_id", wsID,
			"purpose", purpose,
			"error", err,
		)
		return ""
	}
	return cipherText
}

func decryptStoredSecret(ctx context.Context, wsID uuid.UUID, cipherText string) string {
	return decryptStoredSecretForPurposeWithRouter(ctx, nil, wsID, kms.PurposeIntegrationToken, cipherText)
}

func deriveTenantIntegrationKeyStrict(wsID uuid.UUID) ([]byte, error) {
	masterKey, err := resolveMasterIntegrationKey(true)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, masterKey[:])
	mac.Write([]byte("scandrix_integration_kdf_v2:" + wsID.String()))
	return mac.Sum(nil), nil
}

func deriveTenantIntegrationKey(wsID uuid.UUID) []byte {
	key, err := deriveTenantIntegrationKeyStrict(wsID)
	if err != nil {
		return nil
	}
	return key
}

// Pool exposes the underlying connection pool for the few callers that need to
// hand a *pgxpool.Pool to a library which does not accept an interface (the
// health indicators, for example). Prefer a narrow interface over reaching for
// the pool directly in application code.
func (r *Repository) Pool() *pgxpool.Pool {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.Pool
}
