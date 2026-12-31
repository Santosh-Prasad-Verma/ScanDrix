// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package docdiscovery

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultDocTokenBudget defines the default maximum tokens allocated for documentation in reviewer prompts.
	DefaultDocTokenBudget = 2500
	// MaxDocCacheEntries bounds in-memory documentation snippets to prevent unbounded growth.
	MaxDocCacheEntries = 2000
)

type docScopeContextKey struct{}

type docScope struct {
	workspaceID string
	visibility  string
}

// WithDocScope binds workspace ID and repository visibility onto ctx so docdiscovery caching
// and singleflight coalescing remain isolated across tenants and visibility levels.
func WithDocScope(ctx context.Context, workspaceID, visibility string) context.Context {
	ws, vis := normalizeScope(workspaceID, visibility)
	return context.WithValue(ctx, docScopeContextKey{}, docScope{workspaceID: ws, visibility: vis})
}

// DocScopeFromContext extracts normalized workspace ID and visibility scope from ctx.
func DocScopeFromContext(ctx context.Context) (workspaceID, visibility string) {
	if ctx != nil {
		if sc, ok := ctx.Value(docScopeContextKey{}).(docScope); ok {
			return sc.workspaceID, sc.visibility
		}
	}
	return normalizeScope("", "")
}

func normalizeScope(workspaceID, visibility string) (string, string) {
	ws := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(workspaceID)), "\x00", "")
	if ws == "" {
		ws = "global"
	}
	vis := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(visibility)), "\x00", "")
	if vis == "" {
		vis = "public"
	}
	return ws, vis
}

// DocSearchCache provides thread-safe, tenant-namespaced caching and prompt pack assembly
// for third-party library documentation.
type DocSearchCache struct {
	cache map[string]DocumentationSnippet // key: ws\x00vis\x00packageName\x00version
	ttl   time.Duration
	mu    sync.RWMutex
}

// NewDocSearchCache constructs a new documentation search cache.
func NewDocSearchCache(ttl time.Duration) *DocSearchCache {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &DocSearchCache{
		cache: make(map[string]DocumentationSnippet),
		ttl:   ttl,
	}
}

func cacheKeyForScope(workspaceID, visibility, pkg, version string) string {
	ws, vis := normalizeScope(workspaceID, visibility)
	cleanPkg := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(pkg)), "\x00", "")
	cleanVer := strings.ReplaceAll(strings.TrimSpace(version), "\x00", "")
	return ws + "\x00" + vis + "\x00" + cleanPkg + "\x00" + cleanVer
}

// PutSnippet stores a documentation snippet in the global public cache namespace.
func (c *DocSearchCache) PutSnippet(snippet DocumentationSnippet) {
	c.PutSnippetForScope("", "public", snippet)
}

// PutSnippetForScope stores a documentation snippet isolated under workspaceID + visibility.
func (c *DocSearchCache) PutSnippetForScope(workspaceID, visibility string, snippet DocumentationSnippet) {
	if snippet.PackageName == "" {
		return
	}
	if snippet.FetchedAt.IsZero() {
		snippet.FetchedAt = time.Now().UTC()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	k := cacheKeyForScope(workspaceID, visibility, snippet.PackageName, snippet.Version)
	if _, exists := c.cache[k]; !exists && len(c.cache) >= MaxDocCacheEntries {
		now := time.Now().UTC()
		for existingKey, existing := range c.cache {
			if now.Sub(existing.FetchedAt) > c.ttl {
				delete(c.cache, existingKey)
			}
		}
		if len(c.cache) >= MaxDocCacheEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for existingKey, existing := range c.cache {
				if first || existing.FetchedAt.Before(oldestTime) {
					oldestKey = existingKey
					oldestTime = existing.FetchedAt
					first = false
				}
			}
			if !first {
				delete(c.cache, oldestKey)
			}
		}
	}
	c.cache[k] = snippet
}

func (c *DocSearchCache) getSnippetLocked(workspaceID, visibility, pkg, version string) (*DocumentationSnippet, bool) {
	k := cacheKeyForScope(workspaceID, visibility, pkg, version)
	s, found := c.cache[k]
	if !found {
		kFallback := cacheKeyForScope(workspaceID, visibility, pkg, "")
		s, found = c.cache[kFallback]
		if !found {
			return nil, false
		}
	}

	if time.Since(s.FetchedAt) > c.ttl {
		return nil, false
	}

	copied := s
	return &copied, true
}

// GetSnippet retrieves a cached documentation snippet from the global public namespace if present and fresh.
func (c *DocSearchCache) GetSnippet(pkg, version string) (*DocumentationSnippet, bool) {
	return c.GetSnippetForScope("", "public", pkg, version)
}

// GetSnippetForScope retrieves a cached documentation snippet scoped by workspaceID + visibility.
func (c *DocSearchCache) GetSnippetForScope(workspaceID, visibility, pkg, version string) (*DocumentationSnippet, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.getSnippetLocked(workspaceID, visibility, pkg, version)
}

// BuildDocumentationPack constructs a bounded documentation pack from the global public namespace.
func (c *DocSearchCache) BuildDocumentationPack(
	modifiedPackages []PackageDependency,
	maxTokens int,
) *DocumentationPack {
	return c.BuildDocumentationPackForScope("", "public", modifiedPackages, maxTokens)
}

// BuildDocumentationPackForScope constructs a bounded documentation pack scoped by workspaceID + visibility.
func (c *DocSearchCache) BuildDocumentationPackForScope(
	workspaceID, visibility string,
	modifiedPackages []PackageDependency,
	maxTokens int,
) *DocumentationPack {
	if maxTokens <= 0 {
		maxTokens = DefaultDocTokenBudget
	}

	pack := &DocumentationPack{
		ModifiedPackages: modifiedPackages,
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	var matchedSnippets []DocumentationSnippet
	for _, pkg := range modifiedPackages {
		if s, ok := c.getSnippetLocked(workspaceID, visibility, pkg.Name, pkg.Version); ok {
			matchedSnippets = append(matchedSnippets, *s)
		}
	}

	// Sort snippets by relevance score descending
	sort.Slice(matchedSnippets, func(i, j int) bool {
		return matchedSnippets[i].RelevanceScore > matchedSnippets[j].RelevanceScore
	})

	totalTokens := 0
	for _, s := range matchedSnippets {
		cost := s.EstimateTokens()
		if totalTokens+cost > maxTokens {
			continue
		}
		pack.Snippets = append(pack.Snippets, s)
		totalTokens += cost
	}
	pack.TotalEstimatedTokens = totalTokens

	return pack
}

// PreloadStandardLibraryDocs populates standard well-known Go, TypeScript, and Python snippets.
func (c *DocSearchCache) PreloadStandardLibraryDocs() {
	standardSnippets := []DocumentationSnippet{
		{
			PackageName:    "github.com/google/uuid",
			Version:        "v1.6.0",
			Title:          "Google UUID V7 & V4 Usage",
			URL:            "https://pkg.go.dev/github.com/google/uuid",
			Content:        "// NewV7 generates a UUIDv7 (timestamp-ordered):\nu, err := uuid.NewV7()\n// New generates random UUIDv4:\nu := uuid.New()",
			RelevanceScore: 0.9,
			FetchedAt:      time.Now().UTC(),
		},
		{
			PackageName:    "github.com/gin-gonic/gin",
			Version:        "v1.9.1",
			Title:          "Gin Engine Best Practices",
			URL:            "https://pkg.go.dev/github.com/gin-gonic/gin",
			Content:        "// Always use Recovery() and Logger() in production:\nr := gin.New()\nr.Use(gin.Recovery(), gin.Logger())",
			RelevanceScore: 0.85,
			FetchedAt:      time.Now().UTC(),
		},
		{
			PackageName:    "zod",
			Version:        "3.23.8",
			Title:          "Zod Safe Parsing",
			URL:            "https://zod.dev",
			Content:        "const result = schema.safeParse(input);\nif (!result.success) {\n  console.error(result.error);\n}",
			RelevanceScore: 0.9,
			FetchedAt:      time.Now().UTC(),
		},
	}

	for _, s := range standardSnippets {
		c.PutSnippet(s)
	}
}
