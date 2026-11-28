package ingestion

import (
	"context"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

type cachedSecret struct {
	secret    string
	expiresAt time.Time
}

// DynamicSecretResolver resolves webhook secrets dynamically from PostgreSQL with a fallback to static/env defaults.
type DynamicSecretResolver struct {
	repo        *database.Repository
	fallbackMap map[string]string
	cache       sync.Map
}

// NewDynamicSecretResolver creates a resolver that queries the database repository before falling back to static secrets.
func NewDynamicSecretResolver(repo *database.Repository, fallbackMap map[string]string) *DynamicSecretResolver {
	return &DynamicSecretResolver{
		repo:        repo,
		fallbackMap: fallbackMap,
	}
}

// ResolveSecret resolves the secret by querying PostgreSQL for a repository-level or workspace-level webhook secret.
// If none is found or if the database is unreachable, it falls back to the configured provider static secret.
func (r *DynamicSecretResolver) ResolveSecret(provider models.SCMProvider, repoNamespace string) (string, error) {
	cacheKey := string(provider) + ":" + repoNamespace
	now := time.Now()

	if val, ok := r.cache.Load(cacheKey); ok {
		if entry, ok := val.(cachedSecret); ok && now.Before(entry.expiresAt) {
			return entry.secret, nil
		}
	}

	if r.repo != nil && repoNamespace != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		secret, err := r.repo.GetWebhookSecretForRepo(ctx, string(provider), repoNamespace)
		if err == nil && secret != "" {
			r.cache.Store(cacheKey, cachedSecret{secret: secret, expiresAt: now.Add(60 * time.Second)})
			return secret, nil
		}
	}

	if r.fallbackMap != nil {
		if s, ok := r.fallbackMap[cacheKey]; ok && s != "" {
			r.cache.Store(cacheKey, cachedSecret{secret: s, expiresAt: now.Add(60 * time.Second)})
			return s, nil
		}
		if s, ok := r.fallbackMap[string(provider)]; ok && s != "" {
			r.cache.Store(cacheKey, cachedSecret{secret: s, expiresAt: now.Add(60 * time.Second)})
			return s, nil
		}
	}

	r.cache.Store(cacheKey, cachedSecret{secret: "", expiresAt: now.Add(15 * time.Second)})
	return "", nil
}
