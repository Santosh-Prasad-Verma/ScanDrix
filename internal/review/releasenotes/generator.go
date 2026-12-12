package releasenotes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
)

var prRefRe = regexp.MustCompile(`#(\d{1,7})\b`)

// CommitEntry represents one commit included in a release range.
type CommitEntry struct {
	SHA     string
	Subject string
	Body    string
	Author  string
	PRNum   int
}

// ReleaseNoteRecord represents a generated and persisted release note document.
type ReleaseNoteRecord struct {
	ID           uuid.UUID `json:"id"`
	WorkspaceID  uuid.UUID `json:"workspaceId"`
	RepositoryID string    `json:"repositoryId"`
	TagFrom      string    `json:"tagFrom"`
	TagTo        string    `json:"tagTo"`
	Title        string    `json:"title"`
	MarkdownBody string    `json:"markdownBody"`
	CommitCount  int       `json:"commitCount"`
	PRNumbers    []int     `json:"prNumbers"`
	GeneratedBy  string    `json:"generatedBy"`
	CreatedAt    time.Time `json:"createdAt"`
}

// Store persists generated release notes idempotently per (workspace, repo, tagFrom, tagTo).
type Store interface {
	UpsertReleaseNote(ctx context.Context, rec ReleaseNoteRecord) (*ReleaseNoteRecord, error)
	ListReleaseNotes(ctx context.Context, wsID uuid.UUID, repoID string, limit int) ([]ReleaseNoteRecord, error)
}

// GenerateInput supplies commits and metadata across tagFrom..tagTo.
type GenerateInput struct {
	WorkspaceID   uuid.UUID
	RepositoryID  string
	RepoNamespace string
	TagFrom       string
	TagTo         string
	Commits       []CommitEntry
	GeneratedBy   string
}

// Generator produces structured, deterministic release notes serialized by a distributed lock.
type Generator struct {
	store Store
	locks limiter.MultiPodLockCoordinator
}

// NewGenerator constructs a release-notes Generator.
func NewGenerator(store Store, locks limiter.MultiPodLockCoordinator) *Generator {
	if locks == nil {
		locks = limiter.NewRedisDistributedLock(nil, limiter.RedisLockOptions{AllowLocalFallback: true})
	}
	return &Generator{store: store, locks: locks}
}

// Generate formats Conventional Commits and linked PR references into markdown and saves idempotently.
func (g *Generator) Generate(ctx context.Context, in GenerateInput) (*ReleaseNoteRecord, error) {
	if in.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required to generate release notes")
	}
	tagFrom := strings.TrimSpace(in.TagFrom)
	tagTo := strings.TrimSpace(in.TagTo)
	if tagTo == "" {
		return nil, errors.New("tagTo is required")
	}
	if tagFrom == "" {
		tagFrom = "initial"
	}
	repoKey := strings.TrimSpace(in.RepositoryID)
	if repoKey == "" {
		repoKey = strings.TrimSpace(in.RepoNamespace)
	}

	lockKey := fmt.Sprintf("relnotes:%s:%s:%s:%s", in.WorkspaceID.String(), repoKey, tagFrom, tagTo)
	lease, err := g.locks.Acquire(ctx, lockKey, uuid.NewString(), 20*time.Second)
	if err != nil {
		return nil, fmt.Errorf("acquire release notes generation lock: %w", err)
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = g.locks.Release(relCtx, lease)
	}()

	var (
		breaking     []string
		features     []string
		fixes        []string
		performance  []string
		other        []string
		contributors = make(map[string]struct{})
		prNumSet     = make(map[int]struct{})
	)

	for _, c := range in.Commits {
		subj := strings.TrimSpace(c.Subject)
		if subj == "" {
			continue
		}
		if author := strings.TrimSpace(c.Author); author != "" {
			contributors[author] = struct{}{}
		}
		prNum := c.PRNum
		if prNum == 0 {
			if m := prRefRe.FindStringSubmatch(subj + "\n" + c.Body); len(m) == 2 {
				prNum, _ = strconv.Atoi(m[1])
			}
		}
		if prNum > 0 {
			prNumSet[prNum] = struct{}{}
		}

		bullet := formatCommitBullet(c.SHA, subj, c.Author, prNum)
		kind, isBreaking := classifyConventionalCommit(subj, c.Body)
		if isBreaking {
			breaking = append(breaking, bullet)
			continue
		}
		switch kind {
		case "feat":
			features = append(features, bullet)
		case "fix":
			fixes = append(fixes, bullet)
		case "perf", "refactor":
			performance = append(performance, bullet)
		default:
			other = append(other, bullet)
		}
	}

	prList := make([]int, 0, len(prNumSet))
	for p := range prNumSet {
		prList = append(prList, p)
	}
	sort.Ints(prList)

	contribList := make([]string, 0, len(contributors))
	for a := range contributors {
		contribList = append(contribList, a)
	}
	sort.Strings(contribList)

	title := fmt.Sprintf("Release %s", tagTo)
	if tagFrom != "initial" {
		title = fmt.Sprintf("Release %s (%s -> %s)", tagTo, tagFrom, tagTo)
	}

	var md strings.Builder
	md.WriteString("## " + title + "\n\n")
	writeSection(&md, "### Breaking & Security Changes", breaking)
	writeSection(&md, "### Features", features)
	writeSection(&md, "### Bug Fixes", fixes)
	writeSection(&md, "### Performance & Refactoring", performance)
	writeSection(&md, "### Maintenance & Other", other)
	if len(contribList) > 0 {
		md.WriteString("### Contributors\n")
		for _, a := range contribList {
			md.WriteString("- @" + a + "\n")
		}
		md.WriteString("\n")
	}

	rec := ReleaseNoteRecord{
		ID:           uuid.New(),
		WorkspaceID:  in.WorkspaceID,
		RepositoryID: repoKey,
		TagFrom:      tagFrom,
		TagTo:        tagTo,
		Title:        title,
		MarkdownBody: strings.TrimSpace(md.String()),
		CommitCount:  len(in.Commits),
		PRNumbers:    prList,
		GeneratedBy:  strings.TrimSpace(in.GeneratedBy),
		CreatedAt:    time.Now().UTC(),
	}
	if g.store != nil {
		return g.store.UpsertReleaseNote(ctx, rec)
	}
	return &rec, nil
}

func classifyConventionalCommit(subj, body string) (string, bool) {
	lowerSubj := strings.ToLower(subj)
	lowerBody := strings.ToLower(body)
	isBreaking := strings.Contains(lowerBody, "breaking change") || strings.Contains(lowerSubj, "!:")

	colonIdx := strings.Index(lowerSubj, ":")
	if colonIdx > 0 && colonIdx < 24 {
		prefix := lowerSubj[:colonIdx]
		prefix = strings.TrimSuffix(prefix, "!")
		if paren := strings.Index(prefix, "("); paren > 0 {
			prefix = prefix[:paren]
		}
		prefix = strings.TrimSpace(prefix)
		if prefix == "sec" || prefix == "security" {
			return prefix, true
		}
		return prefix, isBreaking
	}
	return "other", isBreaking
}

func formatCommitBullet(sha, subj, author string, prNum int) string {
	shortSHA := sha
	if len(shortSHA) > 7 {
		shortSHA = shortSHA[:7]
	}
	var meta []string
	if shortSHA != "" {
		meta = append(meta, "`"+shortSHA+"`")
	}
	if prNum > 0 && !strings.Contains(subj, fmt.Sprintf("#%d", prNum)) {
		meta = append(meta, fmt.Sprintf("#%d", prNum))
	}
	if author != "" {
		meta = append(meta, "@"+author)
	}
	if len(meta) == 0 {
		return "- " + subj
	}
	return fmt.Sprintf("- %s (%s)", subj, strings.Join(meta, ", "))
}

func writeSection(b *strings.Builder, heading string, items []string) {
	if len(items) == 0 {
		return
	}
	b.WriteString(heading + "\n")
	for _, item := range items {
		b.WriteString(item + "\n")
	}
	b.WriteString("\n")
}

// PgReleaseNotesStore persists pr_release_notes under PostgreSQL RLS.
type PgReleaseNotesStore struct {
	client *database.Client
}

func NewPgReleaseNotesStore(client *database.Client) *PgReleaseNotesStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PgReleaseNotesStore{client: client}
}

func (s *PgReleaseNotesStore) UpsertReleaseNote(ctx context.Context, rec ReleaseNoteRecord) (*ReleaseNoteRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &rec, nil
	}
	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	prJSON, _ := json.Marshal(rec.PRNumbers)
	var saved ReleaseNoteRecord
	err := s.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		var rawPRs []byte
		return tx.QueryRow(ctx, `
			INSERT INTO public.pr_release_notes (
				id, workspace_id, repository_id, tag_from, tag_to, title, markdown_body,
				commit_count, pr_numbers, generated_by, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, now(), now())
			ON CONFLICT (workspace_id, repository_id, tag_from, tag_to) DO UPDATE SET
				title         = EXCLUDED.title,
				markdown_body = EXCLUDED.markdown_body,
				commit_count  = EXCLUDED.commit_count,
				pr_numbers    = EXCLUDED.pr_numbers,
				generated_by  = EXCLUDED.generated_by,
				updated_at    = now()
			RETURNING id, workspace_id, repository_id, tag_from, tag_to, title, markdown_body,
			          commit_count, pr_numbers, generated_by, created_at
		`, rec.ID, rec.WorkspaceID, rec.RepositoryID, rec.TagFrom, rec.TagTo, rec.Title,
			rec.MarkdownBody, rec.CommitCount, string(prJSON), rec.GeneratedBy).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.RepositoryID, &saved.TagFrom, &saved.TagTo,
			&saved.Title, &saved.MarkdownBody, &saved.CommitCount, &rawPRs, &saved.GeneratedBy, &saved.CreatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	if len(rec.PRNumbers) > 0 {
		saved.PRNumbers = append([]int(nil), rec.PRNumbers...)
	}
	return &saved, nil
}

func (s *PgReleaseNotesStore) ListReleaseNotes(ctx context.Context, wsID uuid.UUID, repoID string, limit int) ([]ReleaseNoteRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var out []ReleaseNoteRecord
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, tag_from, tag_to, title, markdown_body,
			       commit_count, pr_numbers, generated_by, created_at
			FROM public.pr_release_notes
			WHERE workspace_id = $1 AND ($2 = '' OR repository_id = $2)
			ORDER BY created_at DESC
			LIMIT $3
		`, wsID, strings.TrimSpace(repoID), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				r      ReleaseNoteRecord
				rawPRs []byte
			)
			if scanErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.RepositoryID, &r.TagFrom, &r.TagTo,
				&r.Title, &r.MarkdownBody, &r.CommitCount, &rawPRs, &r.GeneratedBy, &r.CreatedAt); scanErr != nil {
				return scanErr
			}
			if len(rawPRs) > 0 {
				_ = json.Unmarshal(rawPRs, &r.PRNumbers)
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// MemReleaseNotesStore provides a thread-safe in-memory store for tests.
type MemReleaseNotesStore struct {
	mu    sync.RWMutex
	notes map[string]ReleaseNoteRecord
}

func NewMemReleaseNotesStore() *MemReleaseNotesStore {
	return &MemReleaseNotesStore{notes: make(map[string]ReleaseNoteRecord)}
}

func (m *MemReleaseNotesStore) UpsertReleaseNote(_ context.Context, rec ReleaseNoteRecord) (*ReleaseNoteRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := fmt.Sprintf("%s:%s:%s:%s", rec.WorkspaceID.String(), rec.RepositoryID, rec.TagFrom, rec.TagTo)
	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	m.notes[k] = rec
	cp := rec
	return &cp, nil
}

func (m *MemReleaseNotesStore) ListReleaseNotes(_ context.Context, wsID uuid.UUID, repoID string, limit int) ([]ReleaseNoteRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []ReleaseNoteRecord
	for _, n := range m.notes {
		if n.WorkspaceID == wsID && (repoID == "" || n.RepositoryID == repoID) {
			out = append(out, n)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
