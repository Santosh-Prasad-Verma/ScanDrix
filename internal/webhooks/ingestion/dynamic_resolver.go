package ingestion

import (
	"context"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

// DynamicSecretResolver resolves webhook secrets dynamically from PostgreSQL with a fallback to static/env defaults.
type DynamicSecretResolver struct {
	repo           *database.Repository
	fallbackMap    map[string]string
	cache          *cache.BoundedTTLCache[string]
	hasRepoSecrets bool
}

// NewDynamicSecretResolver creates a resolver that queries the database repository before falling back to static secrets.
func NewDynamicSecretResolver(repo *database.Repository, fallbackMap map[string]string) *DynamicSecretResolver {
	hasRepo := repo != nil
	if !hasRepo {
		for k := range fallbackMap {
			if strings.Contains(k, ":") {
				hasRepo = true
				break
			}
		}
	}
	return &DynamicSecretResolver{
		repo:           repo,
		fallbackMap:    fallbackMap,
		cache:          cache.NewBoundedTTLCache[string](4096),
		hasRepoSecrets: hasRepo,
	}
}

// HasRepoScopedSecrets returns true when DB lookup or per-repo fallback entries exist.
func (r *DynamicSecretResolver) HasRepoScopedSecrets() bool {
	return r != nil && r.hasRepoSecrets
}

// ResolveSecret resolves the secret by querying PostgreSQL for a repository-level or workspace-level webhook secret.
// If none is found or if the database is unreachable, it falls back to the configured provider static secret.
func (r *DynamicSecretResolver) ResolveSecret(provider models.SCMProvider, repoNamespace string) (string, error) {
	cacheKey := string(provider) + ":" + repoNamespace

	if secret, ok := r.cache.Get(cacheKey); ok {
		return secret, nil
	}

	if r.repo != nil && repoNamespace != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		secret, err := r.repo.GetWebhookSecretForRepo(ctx, string(provider), repoNamespace)
		if err == nil && secret != "" {
			r.cache.Set(cacheKey, secret, 60*time.Second)
			return secret, nil
		}
	}

	if r.fallbackMap != nil {
		if s, ok := r.fallbackMap[cacheKey]; ok && s != "" {
			r.cache.Set(cacheKey, s, 60*time.Second)
			return s, nil
		}
		if s, ok := r.fallbackMap[string(provider)]; ok && s != "" {
			r.cache.Set(cacheKey, s, 60*time.Second)
			return s, nil
		}
	}

	r.cache.Set(cacheKey, "", 15*time.Second)
	return "", nil
}
