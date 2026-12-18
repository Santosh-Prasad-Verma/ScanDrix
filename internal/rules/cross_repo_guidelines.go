package rules

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
	"gopkg.in/yaml.v3"
)

const (
	MaxCrossRepoGuidelineEntries = 50
	CrossRepoFetchBudget         = 3 * time.Minute
)

// GuidelineRemovalMode differentiates reversible Web UI opt-outs from `.scandrix.yaml` hard deletions.
type GuidelineRemovalMode string

const (
	GuidelineSoftOptOut GuidelineRemovalMode = "soft_opt_out"
	GuidelineHardErase  GuidelineRemovalMode = "hard_erase"
)

// CrossRepoGuidelineRef identifies a guideline stored in another repository (`owner/repo:path@ref`).
type CrossRepoGuidelineRef struct {
	SourceRepo string `json:"source_repo"`
	FilePath   string `json:"file_path"`
	Ref        string `json:"ref,omitempty"`
}

// CrossRepoGuidelineEntry holds resolved content, matched `applyTo` globs, and opt-out state.
type CrossRepoGuidelineEntry struct {
	SourceRepo   string   `json:"source_repo"`
	FilePath     string   `json:"file_path"`
	ApplyToGlobs []string `json:"apply_to_globs"`
	Content      string   `json:"content"`
	SHA256       string   `json:"sha256"`
	SoftOptedOut bool     `json:"soft_opted_out"`
}

// CrossRepoAccessChecker verifies that the acting user has read access to SourceRepo across orgs before loading content.
type CrossRepoAccessChecker interface {
	CanUserReadRepo(ctx context.Context, userID, workspaceID uuid.UUID, repoSlug string) (bool, error)
}

// CrossRepoContentFetcher reads the raw guideline file from SourceRepo.
type CrossRepoContentFetcher interface {
	FetchGuidelineFile(ctx context.Context, repoSlug, filePath, ref string) (string, error)
}

// GuidelinePreferenceStore persists Web UI soft opt-out state vs `.scandrix.yaml` hard erasure.
type GuidelinePreferenceStore interface {
	SetSoftOptOut(ctx context.Context, workspaceID, actorUserID uuid.UUID, sourceRepo, filePath string, optedOut bool) error
	HardEraseGuideline(ctx context.Context, workspaceID uuid.UUID, sourceRepo, filePath string) error
	ListStates(ctx context.Context, workspaceID uuid.UUID) (map[string]CrossRepoGuidelineEntry, error)
}

// ParseCrossRepoGuidelineRef parses `owner/repo:path/to/file.md[@ref]` cleanly with traversal protection.
func ParseCrossRepoGuidelineRef(spec string) (CrossRepoGuidelineRef, error) {
	trimmed := strings.TrimSpace(spec)
	colonIdx := strings.IndexByte(trimmed, ':')
	if colonIdx <= 0 || colonIdx == len(trimmed)-1 {
		return CrossRepoGuidelineRef{}, fmt.Errorf("invalid cross-repo guideline ref %q: expected repo:path", spec)
	}
	repo := strings.TrimSpace(trimmed[:colonIdx])
	rest := strings.TrimSpace(trimmed[colonIdx+1:])
	ref := ""
	if atIdx := strings.LastIndexByte(rest, '@'); atIdx > 0 {
		ref = strings.TrimSpace(rest[atIdx+1:])
		rest = strings.TrimSpace(rest[:atIdx])
	}
	rest = strings.TrimPrefix(rest, "./")
	if rest == "" || strings.HasPrefix(rest, "/") || strings.Contains(rest, "..") {
		return CrossRepoGuidelineRef{}, fmt.Errorf("unsafe cross-repo guideline path %q", spec)
	}
	if !strings.Contains(repo, "/") || strings.Contains(repo, "..") {
		return CrossRepoGuidelineRef{}, fmt.Errorf("invalid source repository %q", repo)
	}
	return CrossRepoGuidelineRef{SourceRepo: repo, FilePath: rest, Ref: ref}, nil
}

// ParseGuidelineFrontmatter extracts optional `applyTo` globs from YAML frontmatter and returns the stripped Markdown body.
func ParseGuidelineFrontmatter(raw string) ([]string, string) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return []string{"**/*"}, strings.TrimSpace(normalized)
	}
	rest := normalized[4:]
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 {
		return []string{"**/*"}, strings.TrimSpace(normalized)
	}
	fmBlock := rest[:endIdx]
	body := strings.TrimSpace(rest[endIdx+5:])

	var fm struct {
		ApplyTo any `yaml:"applyTo"`
	}
	var globs []string
	if yaml.Unmarshal([]byte(fmBlock), &fm) == nil {
		switch v := fm.ApplyTo.(type) {
		case string:
			for _, part := range strings.Split(v, ",") {
				if g := strings.TrimSpace(part); g != "" {
					globs = append(globs, g)
				}
			}
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					globs = append(globs, strings.TrimSpace(s))
				}
			}
		}
	}
	if len(globs) == 0 {
		globs = []string{"**/*"}
	}
	return globs, body
}

// CrossRepoGuidelineService resolves authorized cross-repo guidelines within the 50-entry / 3-minute caps.
type CrossRepoGuidelineService struct {
	accessChecker CrossRepoAccessChecker
	fetcher       CrossRepoContentFetcher
	store         GuidelinePreferenceStore

	mu    sync.Mutex
	cache map[string]cachedCrossRepoEntry
}

type cachedCrossRepoEntry struct {
	entry     CrossRepoGuidelineEntry
	fetchedAt time.Time
}

// NewCrossRepoGuidelineService constructs a resolver with explicit access check, fetcher, and preference store.
func NewCrossRepoGuidelineService(
	accessChecker CrossRepoAccessChecker,
	fetcher CrossRepoContentFetcher,
	store GuidelinePreferenceStore,
) *CrossRepoGuidelineService {
	return &CrossRepoGuidelineService{
		accessChecker: accessChecker,
		fetcher:       fetcher,
		store:         store,
		cache:         make(map[string]cachedCrossRepoEntry),
	}
}

// ResolveForReview resolves matching cross-repo guidelines for changedFiles using per-user auth checks and hard/soft opt-out filtering.
func (s *CrossRepoGuidelineService) ResolveForReview(
	ctx context.Context,
	workspaceID, userID uuid.UUID,
	refs []string,
	changedFiles []string,
) ([]CrossRepoGuidelineEntry, []string, error) {
	if len(refs) == 0 {
		return nil, nil, nil
	}
	if s.accessChecker == nil {
		return nil, nil, errors.New("cross-repo access checker is required")
	}

	budgetCtx, cancel := context.WithTimeout(ctx, CrossRepoFetchBudget)
	defer cancel()

	var states map[string]CrossRepoGuidelineEntry
	if s.store != nil && workspaceID != uuid.Nil {
		if loaded, err := s.store.ListStates(budgetCtx, workspaceID); err == nil {
			states = loaded
		}
	}

	var matched []CrossRepoGuidelineEntry
	var warnings []string

	for _, rawRef := range refs {
		if len(matched) >= MaxCrossRepoGuidelineEntries {
			warnings = append(warnings, fmt.Sprintf("cross-repo guidelines capped at %d entries", MaxCrossRepoGuidelineEntries))
			break
		}
		if budgetCtx.Err() != nil {
			warnings = append(warnings, "cross-repo guideline fetch exceeded 3m budget; returning partial entries")
			break
		}
		parsed, err := ParseCrossRepoGuidelineRef(rawRef)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}

		// Per-user authorization check across repositories/organizations before serving cached or live content.
		allowed, authErr := s.accessChecker.CanUserReadRepo(budgetCtx, userID, workspaceID, parsed.SourceRepo)
		if authErr != nil || !allowed {
			warnings = append(warnings, fmt.Sprintf("access denied or unavailable for cross-repo guideline %s:%s", parsed.SourceRepo, parsed.FilePath))
			continue
		}

		key := parsed.SourceRepo + ":" + parsed.FilePath
		if st, ok := states[key]; ok && st.SoftOptedOut {
			continue
		}

		entry, err := s.fetchOrCache(budgetCtx, parsed)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("failed fetching guideline %s: %v", key, err))
			continue
		}
		if guidelineMatchesAnyFile(entry.ApplyToGlobs, changedFiles) {
			matched = append(matched, entry)
		}
	}
	return matched, warnings, nil
}

func (s *CrossRepoGuidelineService) fetchOrCache(ctx context.Context, ref CrossRepoGuidelineRef) (CrossRepoGuidelineEntry, error) {
	cacheKey := ref.SourceRepo + ":" + ref.FilePath + "@" + ref.Ref
	s.mu.Lock()
	if cached, ok := s.cache[cacheKey]; ok && time.Since(cached.fetchedAt) < CrossRepoFetchBudget {
		s.mu.Unlock()
		return cached.entry, nil
	}
	s.mu.Unlock()

	if s.fetcher == nil {
		return CrossRepoGuidelineEntry{}, errors.New("cross-repo content fetcher not configured")
	}
	raw, err := s.fetcher.FetchGuidelineFile(ctx, ref.SourceRepo, ref.FilePath, ref.Ref)
	if err != nil {
		return CrossRepoGuidelineEntry{}, err
	}
	globs, body := ParseGuidelineFrontmatter(raw)
	sum := sha256.Sum256([]byte(body))
	entry := CrossRepoGuidelineEntry{
		SourceRepo:   ref.SourceRepo,
		FilePath:     ref.FilePath,
		ApplyToGlobs: globs,
		Content:      body,
		SHA256:       hex.EncodeToString(sum[:]),
	}

	s.mu.Lock()
	if len(s.cache) >= MaxCrossRepoGuidelineEntries*2 {
		clear(s.cache)
	}
	s.cache[cacheKey] = cachedCrossRepoEntry{entry: entry, fetchedAt: time.Now()}
	s.mu.Unlock()
	return entry, nil
}

// ApplyRemoval applies Web UI soft opt-out (`soft_opted_out = true`) vs `.scandrix.yaml` hard deletion.
func (s *CrossRepoGuidelineService) ApplyRemoval(
	ctx context.Context,
	workspaceID, actorUserID uuid.UUID,
	sourceRepo, filePath string,
	mode GuidelineRemovalMode,
) error {
	if s.store == nil {
		return errors.New("guideline preference store unavailable")
	}
	if mode == GuidelineSoftOptOut {
		return s.store.SetSoftOptOut(ctx, workspaceID, actorUserID, sourceRepo, filePath, true)
	}
	if mode == GuidelineHardErase {
		s.mu.Lock()
		for k := range s.cache {
			if strings.HasPrefix(k, sourceRepo+":"+filePath+"@") {
				delete(s.cache, k)
			}
		}
		s.mu.Unlock()
		return s.store.HardEraseGuideline(ctx, workspaceID, sourceRepo, filePath)
	}
	return fmt.Errorf("unknown guideline removal mode %q", mode)
}

func guidelineMatchesAnyFile(globs, changedFiles []string) bool {
	if len(changedFiles) == 0 {
		return true
	}
	for _, file := range changedFiles {
		clean := strings.TrimPrefix(strings.TrimSpace(file), "./")
		for _, g := range globs {
			pat := strings.TrimPrefix(strings.TrimSpace(g), "./")
			if pat == "" || pat == "*" || pat == "**" || pat == "**/*" || utils.MatchDoublestarGlob(pat, clean) {
				return true
			}
		}
	}
	return false
}

// PostgresGuidelinePreferenceStore implements GuidelinePreferenceStore backed by `public.cross_repo_guidelines`.
type PostgresGuidelinePreferenceStore struct {
	db *database.Client
}

// NewPostgresGuidelinePreferenceStore constructs a Postgres-backed preference store.
func NewPostgresGuidelinePreferenceStore(db *database.Client) *PostgresGuidelinePreferenceStore {
	return &PostgresGuidelinePreferenceStore{db: db}
}

// SetSoftOptOut updates `soft_opted_out` without deleting audit history.
func (p *PostgresGuidelinePreferenceStore) SetSoftOptOut(
	ctx context.Context,
	workspaceID, actorUserID uuid.UUID,
	sourceRepo, filePath string,
	optedOut bool,
) error {
	if p == nil || p.db == nil {
		return errors.New("guideline database store unavailable")
	}
	return p.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.cross_repo_guidelines (
				workspace_id, source_repo, file_path, content, sha256, soft_opted_out, opted_out_by, opted_out_at, updated_at
			) VALUES ($1, $2, $3, '', '', $4, $5, CASE WHEN $4 THEN now() ELSE NULL END, now())
			ON CONFLICT (workspace_id, source_repo, file_path) DO UPDATE
			SET soft_opted_out = EXCLUDED.soft_opted_out,
			    opted_out_by = EXCLUDED.opted_out_by,
			    opted_out_at = EXCLUDED.opted_out_at,
			    updated_at = now()
		`, workspaceID, sourceRepo, filePath, optedOut, actorUserID)
		return err
	})
}

// HardEraseGuideline permanently deletes the guideline row on `.scandrix.yaml` erasure.
func (p *PostgresGuidelinePreferenceStore) HardEraseGuideline(ctx context.Context, workspaceID uuid.UUID, sourceRepo, filePath string) error {
	if p == nil || p.db == nil {
		return errors.New("guideline database store unavailable")
	}
	return p.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			DELETE FROM public.cross_repo_guidelines
			WHERE workspace_id = $1 AND source_repo = $2 AND file_path = $3
		`, workspaceID, sourceRepo, filePath)
		return err
	})
}

// ListStates returns stored cross-repo guideline preferences keyed by `repo:path`.
func (p *PostgresGuidelinePreferenceStore) ListStates(ctx context.Context, workspaceID uuid.UUID) (map[string]CrossRepoGuidelineEntry, error) {
	if p == nil || p.db == nil {
		return map[string]CrossRepoGuidelineEntry{}, nil
	}
	out := make(map[string]CrossRepoGuidelineEntry)
	err := p.db.ExecWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT source_repo, file_path, apply_to_globs, content, sha256, soft_opted_out
			FROM public.cross_repo_guidelines
			WHERE workspace_id = $1
		`, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e CrossRepoGuidelineEntry
			var globsRaw []byte
			if scanErr := rows.Scan(&e.SourceRepo, &e.FilePath, &globsRaw, &e.Content, &e.SHA256, &e.SoftOptedOut); scanErr != nil {
				return scanErr
			}
			_ = json.Unmarshal(globsRaw, &e.ApplyToGlobs)
			out[e.SourceRepo+":"+e.FilePath] = e
		}
		return rows.Err()
	})
	return out, err
}
