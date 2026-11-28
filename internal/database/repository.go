package database

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/crypto"
)

// tokenEncryptionKey is derived from the INTEGRATION_ENCRYPTION_KEY env var
// (or KMS_MASTER_KEY as fallback). It must NEVER be hardcoded in source.
// Generate with: openssl rand -hex 32
var (
	tokenEncryptionKey [32]byte
	kmsEnvelopeEngine  *kms.KMSEnvelopeEngine
)

func init() {
	_ = godotenv.Load()
	_ = godotenv.Load(".env")
	_ = godotenv.Load("ScanDrix/.env")
	_ = godotenv.Load("../ScanDrix/.env")
	_ = godotenv.Load("../.env")
	_ = godotenv.Load("../../.env")
	_ = godotenv.Load("../../../.env")
	if home, err := os.UserHomeDir(); err == nil {
		_ = godotenv.Load(filepath.Join(home, ".config", "scandrix", ".env"))
		_ = godotenv.Load(filepath.Join(home, ".scandrix", ".env"))
	}
	raw := os.Getenv("INTEGRATION_ENCRYPTION_KEY")
	if raw == "" {
		raw = os.Getenv("KMS_MASTER_KEY")
	}
	if raw == "" {
		raw = os.Getenv("SCANDRIX_MASTER_ENCRYPTION_KEY")
	}
	if raw == "" {
		raw = os.Getenv("DATABASE_ENCRYPTION_KEY")
	}
	if raw == "" {
		raw = os.Getenv("SCANDRIX_ENCRYPTION_KEY")
	}
	if raw != "" {
		tokenEncryptionKey = sha256.Sum256([]byte(raw))
		if staticKMS, err := kms.NewStaticKeyKMS(tokenEncryptionKey[:], "scandrix-db-master-key"); err == nil {
			kmsEnvelopeEngine = kms.NewKMSEnvelopeEngine(staticKMS)
		}
	}
}

// Repository provides clean-room, parameterized database operations adhering to Master Rule 5.3.
type Repository struct {
	client *Client
	cache  *cache.Client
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

func decryptStoredSecret(ctx context.Context, wsID uuid.UUID, cipherText string) string {
	if cipherText == "" {
		return ""
	}
	// 1. Check for 2-tier KMS Envelope JSON (NIST SP 800-57 envelope encryption)
	if strings.HasPrefix(strings.TrimSpace(cipherText), "{") && kmsEnvelopeEngine != nil {
		if dec, err := kmsEnvelopeEngine.DecryptString(ctx, cipherText); err == nil && dec != "" {
			return dec
		}
	}
	// 2. Fall back to tenant key AES-GCM
	tenantKey := deriveTenantIntegrationKey(wsID)
	if dec, err := crypto.DecryptStringAESGCM(tenantKey, cipherText); err == nil && dec != "" {
		return dec
	}
	// 3. Fall back to master tokenEncryptionKey AES-GCM
	if dec, err := crypto.DecryptStringAESGCM(tokenEncryptionKey[:], cipherText); err == nil && dec != "" {
		return dec
	}
	return cipherText
}

func deriveTenantIntegrationKey(wsID uuid.UUID) []byte {
	masterKey := tokenEncryptionKey[:]
	if raw := os.Getenv("SCANDRIX_MASTER_ENCRYPTION_KEY"); raw != "" {
		k := sha256.Sum256([]byte(raw))
		masterKey = k[:]
	} else if raw := os.Getenv("DATABASE_ENCRYPTION_KEY"); raw != "" {
		k := sha256.Sum256([]byte(raw))
		masterKey = k[:]
	}
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("scandrix_integration_kdf_v2:" + wsID.String()))
	return mac.Sum(nil)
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
