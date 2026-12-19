package kms

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/cache/limiter"
)

// TenantKMSBinding persists per-tenant CMEK provider binding configuration.
type TenantKMSBinding struct {
	ID            uuid.UUID  `json:"id"`
	WorkspaceID   uuid.UUID  `json:"workspaceId"`
	Provider      string     `json:"provider"`
	KeyURI        string     `json:"keyUri"`
	Region        string     `json:"region,omitempty"`
	Endpoint      string     `json:"endpoint,omitempty"`
	KeyVersion    int        `json:"keyVersion"`
	Active        bool       `json:"active"`
	LastRotatedAt *time.Time `json:"lastRotatedAt,omitempty"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

// BindingStore abstracts RLS persistence for workspace_kms_bindings.
type BindingStore interface {
	GetBinding(ctx context.Context, wsID uuid.UUID) (*TenantKMSBinding, error)
	UpsertBinding(ctx context.Context, b TenantKMSBinding) (*TenantKMSBinding, error)
	BumpKeyVersion(ctx context.Context, wsID uuid.UUID) (*TenantKMSBinding, error)
}

// ProviderFactory builds a Cloud/Local MasterKeyProvider for a workspace binding.
type ProviderFactory func(binding TenantKMSBinding) (MasterKeyProvider, error)

// TenantKMSRouter resolves tenant CMEK providers vs platform master KMS fallback,
// bounding cached provider state in a sharded LRU with zeroization on eviction.
type TenantKMSRouter struct {
	store       BindingStore
	fallback    MasterKeyProvider
	factory     ProviderFactory
	engineCache *limiter.BoundedCache
}

// NewTenantKMSRouter constructs a multi-tenant CMEK router.
func NewTenantKMSRouter(store BindingStore, fallback MasterKeyProvider, factory ProviderFactory) *TenantKMSRouter {
	return &TenantKMSRouter{
		store:    store,
		fallback: fallback,
		factory:  factory,
		engineCache: limiter.NewBoundedCache(limiter.BoundedCacheConfig{
			MaxEntries:    2048,
			SweepInterval: 10 * time.Minute,
			OnEvict: func(_ string, val any) {
				if raw, ok := val.([]byte); ok {
					for i := range raw {
						raw[i] = 0
					}
				}
			},
		}),
	}
}

var (
	// ErrTenantKMSRevoked is returned when a workspace's CMEK binding was deactivated/revoked.
	ErrTenantKMSRevoked = errors.New("tenant CMEK binding is revoked or inactive")
	// ErrTenantKMSMismatch is returned when an envelope references a CMK binding that is missing or mismatched.
	ErrTenantKMSMismatch = errors.New("tenant CMEK binding missing or does not match envelope")
)

func (r *TenantKMSRouter) Stop() {
	if r != nil && r.engineCache != nil {
		r.engineCache.Stop()
	}
}

// InvalidateWorkspace evicts any cached CMEK engine for wsID so revocation/rotation takes effect immediately.
func (r *TenantKMSRouter) InvalidateWorkspace(wsID uuid.UUID) {
	if r != nil && r.engineCache != nil && wsID != uuid.Nil {
		r.engineCache.Delete(wsID.String())
	}
}

func bindingFingerprint(b TenantKMSBinding) string {
	return fmt.Sprintf("%s|%s|%s|%s|%d|%t",
		strings.ToLower(strings.TrimSpace(b.Provider)),
		strings.TrimSpace(b.KeyURI),
		strings.TrimSpace(b.Region),
		strings.TrimSpace(b.Endpoint),
		b.KeyVersion,
		b.Active,
	)
}

// ResolveEngine returns the active KMSEnvelopeEngine and key identifier for wsID.
func (r *TenantKMSRouter) ResolveEngine(ctx context.Context, wsID uuid.UUID, defaultKeyID string) (*KMSEnvelopeEngine, string, error) {
	eng, keyID, _, _, err := r.resolveForWorkspace(ctx, wsID, defaultKeyID)
	return eng, keyID, err
}

func (r *TenantKMSRouter) resolveForWorkspace(ctx context.Context, wsID uuid.UUID, defaultKeyID string) (*KMSEnvelopeEngine, string, string, *TenantKMSBinding, error) {
	if r == nil {
		return nil, "", "", nil, errors.New("TenantKMSRouter is nil")
	}
	if r.store != nil && wsID != uuid.Nil {
		binding, err := r.store.GetBinding(ctx, wsID)
		if err != nil {
			return nil, "", "", nil, fmt.Errorf("resolve tenant KMS binding: %w", err)
		}
		if binding != nil && strings.TrimSpace(binding.Provider) != "" && binding.Provider != "local_env" {
			if !binding.Active {
				r.InvalidateWorkspace(wsID)
				return nil, "", "", binding, ErrTenantKMSRevoked
			}
			fp := bindingFingerprint(*binding)
			if r.engineCache != nil {
				if cached, ok := r.engineCache.Get(ctx, wsID.String()); ok {
					if pair, ok := cached.(cachedKMSEntry); ok && pair.engine != nil && pair.fingerprint == fp {
						return pair.engine, pair.keyID, pair.provider, binding, nil
					}
				}
			}
			if r.factory == nil {
				return nil, "", "", binding, errors.New("tenant CMEK factory is unavailable")
			}
			prov, err := r.factory(*binding)
			if err != nil {
				return nil, "", "", binding, err
			}
			eng := NewKMSEnvelopeEngine(prov)
			if r.engineCache != nil {
				r.engineCache.Set(ctx, wsID.String(), cachedKMSEntry{
					engine:      eng,
					keyID:       binding.KeyURI,
					provider:    binding.Provider,
					fingerprint: fp,
				}, 15*time.Minute)
			}
			return eng, binding.KeyURI, binding.Provider, binding, nil
		}
	}
	if r.fallback == nil {
		return nil, "", "", nil, errors.New("no fallback MasterKeyProvider configured")
	}
	return NewKMSEnvelopeEngine(r.fallback), defaultKeyID, "platform", nil, nil
}

// RotateWorkspaceKey rotates the workspace binding version and invalidates cached wrappers cleanly.
func (r *TenantKMSRouter) RotateWorkspaceKey(ctx context.Context, wsID uuid.UUID) (*TenantKMSBinding, error) {
	if r.store == nil || wsID == uuid.Nil {
		return nil, errors.New("tenant KMS binding store unavailable")
	}
	binding, err := r.store.GetBinding(ctx, wsID)
	if err != nil {
		return nil, err
	}
	if binding == nil {
		return nil, errors.New("workspace has no configured CMEK binding")
	}
	if r.factory != nil {
		if prov, fErr := r.factory(*binding); fErr == nil && prov != nil {
			if _, rotErr := prov.Rotate(ctx, binding.KeyURI); rotErr != nil {
				return nil, fmt.Errorf("upstream CMEK rotate failed: %w", rotErr)
			}
		}
	}
	updated, err := r.store.BumpKeyVersion(ctx, wsID)
	if err != nil {
		return nil, err
	}
	r.InvalidateWorkspace(wsID)
	return updated, nil
}

type cachedKMSEntry struct {
	engine      *KMSEnvelopeEngine
	keyID       string
	provider    string
	fingerprint string
}

// MemKMSBindingStore implements BindingStore in memory for tests.
type MemKMSBindingStore struct {
	mu       sync.RWMutex
	bindings map[uuid.UUID]TenantKMSBinding
}

func NewMemKMSBindingStore() *MemKMSBindingStore {
	return &MemKMSBindingStore{bindings: make(map[uuid.UUID]TenantKMSBinding)}
}

func (m *MemKMSBindingStore) GetBinding(_ context.Context, wsID uuid.UUID) (*TenantKMSBinding, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.bindings[wsID]
	if !ok {
		return nil, nil
	}
	cp := b
	return &cp, nil
}

func (m *MemKMSBindingStore) UpsertBinding(_ context.Context, b TenantKMSBinding) (*TenantKMSBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.ID == uuid.Nil {
		b.ID = uuid.New()
	}
	if b.KeyVersion <= 0 {
		b.KeyVersion = 1
	}
	b.UpdatedAt = time.Now().UTC()
	m.bindings[b.WorkspaceID] = b
	cp := b
	return &cp, nil
}

func (m *MemKMSBindingStore) BumpKeyVersion(_ context.Context, wsID uuid.UUID) (*TenantKMSBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.bindings[wsID]
	if !ok {
		return nil, errors.New("binding not found")
	}
	b.KeyVersion++
	now := time.Now().UTC()
	b.LastRotatedAt = &now
	b.UpdatedAt = now
	m.bindings[wsID] = b
	cp := b
	return &cp, nil
}

// NewCloudProviderFromEnv constructs the cloud/HSM MasterKeyProvider matching a tenant CMEK binding
// using runtime secret manager environment variables (Master Rule 1.1).
func NewCloudProviderFromEnv(b TenantKMSBinding) (MasterKeyProvider, error) {
	switch strings.ToLower(strings.TrimSpace(b.Provider)) {
	case "aws_kms":
		return NewAWSKMSProvider(CloudKMSConfig{
			Provider:     b.Provider,
			KeyURI:       b.KeyURI,
			Region:       b.Region,
			Endpoint:     b.Endpoint,
			AccessKey:    os.Getenv("AWS_ACCESS_KEY_ID"),
			SecretKey:    os.Getenv("AWS_SECRET_ACCESS_KEY"),
			SessionToken: os.Getenv("AWS_SESSION_TOKEN"),
		})
	case "gcp_kms":
		return NewGCPKMSProvider(CloudKMSConfig{
			Provider:    b.Provider,
			KeyURI:      b.KeyURI,
			Endpoint:    b.Endpoint,
			BearerToken: os.Getenv("GCP_KMS_ACCESS_TOKEN"),
		})
	case "azure_kv":
		return NewAzureKeyVaultProvider(CloudKMSConfig{
			Provider:    b.Provider,
			KeyURI:      b.KeyURI,
			Endpoint:    b.Endpoint,
			BearerToken: os.Getenv("AZURE_KV_ACCESS_TOKEN"),
		})
	case "vault_transit":
		endpoint := strings.TrimSpace(b.Endpoint)
		if endpoint == "" {
			endpoint = strings.TrimSpace(os.Getenv("VAULT_ADDR"))
		}
		cfg, err := vaultConfigFromEnv(endpoint, b.KeyURI)
		if err != nil {
			return nil, err
		}
		return NewVaultTransitProvider(cfg)
	default:
		return nil, fmt.Errorf("unsupported cloud CMEK provider %q", b.Provider)
	}
}

func vaultConfigFromEnv(endpoint, keyURI string) (CloudKMSConfig, error) {
	derived := false
	if raw := strings.TrimSpace(os.Getenv("VAULT_TRANSIT_DERIVED")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			return CloudKMSConfig{}, errors.New("VAULT_TRANSIT_DERIVED must be a boolean")
		}
		derived = parsed
	}
	return CloudKMSConfig{
		Provider:        "vault_transit",
		KeyURI:          strings.TrimSpace(keyURI),
		Endpoint:        strings.TrimSpace(endpoint),
		BearerToken:     os.Getenv("VAULT_TOKEN"),
		Namespace:       os.Getenv("VAULT_NAMESPACE"),
		MountPath:       os.Getenv("VAULT_TRANSIT_MOUNT"),
		AuthMountPath:   os.Getenv("VAULT_APPROLE_MOUNT"),
		AppRoleID:       os.Getenv("VAULT_ROLE_ID"),
		AppRoleSecretID: os.Getenv("VAULT_SECRET_ID"),
		DerivedContext:  derived,
	}, nil
}

// NewFallbackMasterKeyFromEnv builds the platform envelope fallback provider.
// When VAULT_ADDR is configured, HashiCorp Vault / OpenBao Transit is used as the platform KEK
// (failing closed on missing/invalid credentials rather than downgrading to a static key).
// Otherwise falls back to KMS_MASTER_KEY env vars, or an ephemeral in-memory key in non-production.
func NewFallbackMasterKeyFromEnv(env string) (MasterKeyProvider, error) {
	if vaultAddr := strings.TrimSpace(os.Getenv("VAULT_ADDR")); vaultAddr != "" {
		keyName := strings.TrimSpace(os.Getenv("VAULT_TRANSIT_KEY"))
		if keyName == "" {
			keyName = PlatformFallbackKeyID
		}
		cfg, err := vaultConfigFromEnv(vaultAddr, keyName)
		if err != nil {
			return nil, err
		}
		hasStaticToken := strings.TrimSpace(cfg.BearerToken) != ""
		hasAppRole := strings.TrimSpace(cfg.AppRoleID) != "" && strings.TrimSpace(cfg.AppRoleSecretID) != ""
		if !hasStaticToken && !hasAppRole {
			return nil, errors.New("VAULT_ADDR is set but neither VAULT_TOKEN nor VAULT_ROLE_ID+VAULT_SECRET_ID is configured")
		}
		return NewVaultTransitProvider(cfg)
	}
	for _, envName := range []string{
		"KMS_MASTER_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"SCANDRIX_ENCRYPTION_KEY",
		"INTEGRATION_ENCRYPTION_KEY",
		"DATABASE_ENCRYPTION_KEY",
		"APP_ENCRYPTION_KEY",
	} {
		if raw := strings.TrimSpace(os.Getenv(envName)); raw != "" {
			sum := sha256.Sum256([]byte(raw))
			return NewStaticKeyKMS(sum[:], PlatformFallbackKeyID)
		}
	}
	cleanEnv := strings.ToLower(strings.TrimSpace(env))
	if cleanEnv == "production" || cleanEnv == "prod" || cleanEnv == "staging" || cleanEnv == "stage" {
		return nil, errors.New("KMS_MASTER_KEY must be configured in production/staging")
	}
	return NewLocalMemoryKMS("scandrix-dev-master")
}
