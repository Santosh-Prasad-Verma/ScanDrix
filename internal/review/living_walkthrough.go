package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
)

// GitHubCommentMaxBytes matches GitHub's strict 65,536-character issue comment ceiling.
const GitHubCommentMaxBytes = 65536

// StickyCommentBodyReader optionally fetches an existing sticky comment's ID and Markdown body
// before updating it in-place so human-toggled checkboxes are preserved across force-pushes.
type StickyCommentBodyReader interface {
	FindStickyIssueComment(ctx context.Context, owner, repo string, pullNumber int, marker string) (int64, string, error)
}

// WalkthroughCheckbox defines one interactive task-list entry embedded inside the sticky PR comment.
type WalkthroughCheckbox struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Checked bool   `json:"checked"`
}

// WalkthroughSections groups optional modular sections composed into the live walkthrough doc.
type WalkthroughSections struct {
	SlopBanner         string
	RiskBadge          string
	SecurityArchReview string
	LinkedIssues       string
	PreMergeChecks     string
	SequenceDiagram    string
	Checklist          []WalkthroughCheckbox
	BudgetMaxBytes     int
}

// WalkthroughDocumentRecord mirrors `public.walkthrough_documents` under PostgreSQL tenant RLS.
type WalkthroughDocumentRecord struct {
	ID                uuid.UUID       `json:"id"`
	WorkspaceID       uuid.UUID       `json:"workspaceId"`
	RepositoryID      *uuid.UUID      `json:"repositoryId,omitempty"`
	RepoNamespace     string          `json:"repoNamespace"`
	PullNumber        int             `json:"pullNumber"`
	Provider          string          `json:"provider"`
	StickyCommentID   int64           `json:"stickyCommentId"`
	ExternalCommentID string          `json:"externalCommentId"`
	HeadSHA           string          `json:"headSha"`
	Version           int             `json:"version"`
	ContentHash       string          `json:"contentHash"`
	MarkdownBody      string          `json:"markdownBody"`
	CheckboxStates    map[string]bool `json:"checkboxStates"`
	SectionsJSON      map[string]any  `json:"sectionsJson"`
	MermaidValid      bool            `json:"mermaidValid"`
	TruncatedBytes    int             `json:"truncatedBytes"`
	UpdatedByLock     string          `json:"updatedByLock"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

// WalkthroughStore persists live PR walkthrough state across incremental review updates.
type WalkthroughStore interface {
	GetWalkthroughDocument(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (*WalkthroughDocumentRecord, error)
	UpsertWalkthroughDocument(ctx context.Context, rec WalkthroughDocumentRecord) (*WalkthroughDocumentRecord, error)
}

// PostgresWalkthroughStore persists `walkthrough_documents` inside `ExecWithTenant`.
type PostgresWalkthroughStore struct {
	client *database.Client
}

// NewPostgresWalkthroughStore constructs a Postgres-backed WalkthroughStore.
func NewPostgresWalkthroughStore(client *database.Client) *PostgresWalkthroughStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PostgresWalkthroughStore{client: client}
}

func (s *PostgresWalkthroughStore) GetWalkthroughDocument(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (*WalkthroughDocumentRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return nil, nil
	}
	var rec WalkthroughDocumentRecord
	var found bool
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var cbRaw, secRaw []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, repo_namespace, pull_number, provider,
			       sticky_comment_id, external_comment_id, head_sha, version, content_hash,
			       markdown_body, checkbox_states, sections_json, mermaid_valid, truncated_bytes,
			       updated_by_lock, updated_at
			FROM public.walkthrough_documents
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3
		`, wsID, strings.TrimSpace(repoNS), prNumber).Scan(
			&rec.ID, &rec.WorkspaceID, &rec.RepositoryID, &rec.RepoNamespace, &rec.PullNumber, &rec.Provider,
			&rec.StickyCommentID, &rec.ExternalCommentID, &rec.HeadSHA, &rec.Version, &rec.ContentHash,
			&rec.MarkdownBody, &cbRaw, &secRaw, &rec.MermaidValid, &rec.TruncatedBytes,
			&rec.UpdatedByLock, &rec.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		rec.CheckboxStates = map[string]bool{}
		_ = json.Unmarshal(cbRaw, &rec.CheckboxStates)
		rec.SectionsJSON = map[string]any{}
		_ = json.Unmarshal(secRaw, &rec.SectionsJSON)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &rec, nil
}

func (s *PostgresWalkthroughStore) UpsertWalkthroughDocument(ctx context.Context, rec WalkthroughDocumentRecord) (*WalkthroughDocumentRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &rec, nil
	}
	if rec.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required to save walkthrough document")
	}
	if rec.CheckboxStates == nil {
		rec.CheckboxStates = map[string]bool{}
	}
	if rec.SectionsJSON == nil {
		rec.SectionsJSON = map[string]any{}
	}
	cbRaw, _ := json.Marshal(rec.CheckboxStates)
	secRaw, _ := json.Marshal(rec.SectionsJSON)
	if rec.Provider == "" {
		rec.Provider = "github"
	}
	if rec.ContentHash == "" {
		sum := sha256.Sum256([]byte(rec.MarkdownBody))
		rec.ContentHash = hex.EncodeToString(sum[:])
	}

	var saved WalkthroughDocumentRecord
	err := s.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		var outCB, outSec []byte
		return tx.QueryRow(ctx, `
			INSERT INTO public.walkthrough_documents (
				workspace_id, repository_id, repo_namespace, pull_number, provider,
				sticky_comment_id, external_comment_id, head_sha, version, content_hash,
				markdown_body, checkbox_states, sections_json, mermaid_valid, truncated_bytes,
				updated_by_lock, updated_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, 1, $9,
				$10, $11::jsonb, $12::jsonb, $13, $14,
				$15, now()
			)
			ON CONFLICT (workspace_id, repo_namespace, pull_number) DO UPDATE SET
				repository_id = COALESCE(EXCLUDED.repository_id, public.walkthrough_documents.repository_id),
				sticky_comment_id = CASE WHEN EXCLUDED.sticky_comment_id > 0 THEN EXCLUDED.sticky_comment_id ELSE public.walkthrough_documents.sticky_comment_id END,
				external_comment_id = CASE WHEN EXCLUDED.external_comment_id <> '' THEN EXCLUDED.external_comment_id ELSE public.walkthrough_documents.external_comment_id END,
				head_sha = EXCLUDED.head_sha,
				version = public.walkthrough_documents.version + 1,
				content_hash = EXCLUDED.content_hash,
				markdown_body = EXCLUDED.markdown_body,
				checkbox_states = EXCLUDED.checkbox_states,
				sections_json = EXCLUDED.sections_json,
				mermaid_valid = EXCLUDED.mermaid_valid,
				truncated_bytes = EXCLUDED.truncated_bytes,
				updated_by_lock = EXCLUDED.updated_by_lock,
				updated_at = now()
			RETURNING id, workspace_id, repository_id, repo_namespace, pull_number, provider,
			          sticky_comment_id, external_comment_id, head_sha, version, content_hash,
			          markdown_body, checkbox_states, sections_json, mermaid_valid, truncated_bytes,
			          updated_by_lock, updated_at
		`, rec.WorkspaceID, rec.RepositoryID, strings.TrimSpace(rec.RepoNamespace), rec.PullNumber, rec.Provider,
			rec.StickyCommentID, rec.ExternalCommentID, rec.HeadSHA, rec.ContentHash,
			rec.MarkdownBody, string(cbRaw), string(secRaw), rec.MermaidValid, rec.TruncatedBytes,
			rec.UpdatedByLock,
		).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.RepositoryID, &saved.RepoNamespace, &saved.PullNumber, &saved.Provider,
			&saved.StickyCommentID, &saved.ExternalCommentID, &saved.HeadSHA, &saved.Version, &saved.ContentHash,
			&saved.MarkdownBody, &outCB, &outSec, &saved.MermaidValid, &saved.TruncatedBytes,
			&saved.UpdatedByLock, &saved.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	saved.CheckboxStates = rec.CheckboxStates
	saved.SectionsJSON = rec.SectionsJSON
	return &saved, nil
}

var (
	taskCheckboxLineRe = regexp.MustCompile(`(?m)^\s*[-*]\s+\[([ xX])\]\s+(.+?)\s*$`)
	htmlTagStripRe     = regexp.MustCompile(`<[^>]+>`)
	nonAlnumSpaceRe    = regexp.MustCompile(`[^a-z0-9]+`)
)

// NormalizeCheckboxKey turns a task label into a deterministic key immune to spacing/markdown edits.
func NormalizeCheckboxKey(label string) string {
	cleaned := htmlTagStripRe.ReplaceAllString(label, "")
	cleaned = strings.ToLower(strings.TrimSpace(cleaned))
	cleaned = nonAlnumSpaceRe.ReplaceAllString(cleaned, "_")
	return strings.Trim(cleaned, "_")
}

// ExtractCheckboxStates parses Markdown task list checkboxes from an existing walkthrough comment.
func ExtractCheckboxStates(markdown string) map[string]bool {
	out := make(map[string]bool)
	for _, m := range taskCheckboxLineRe.FindAllStringSubmatch(markdown, -1) {
		if len(m) != 3 {
			continue
		}
		key := NormalizeCheckboxKey(m[2])
		if key == "" {
			continue
		}
		checked := strings.EqualFold(m[1], "x")
		if existing, ok := out[key]; !ok || checked {
			out[key] = existing || checked
		}
	}
	return out
}

// MergePreservedCheckboxes combines stored DB states, live comment states, and incoming checkbox items,
// preserving human-checked `[x]` selections optimistically across subsequent commit updates.
func MergePreservedCheckboxes(items []WalkthroughCheckbox, persisted, liveComment map[string]bool) ([]WalkthroughCheckbox, map[string]bool) {
	mergedStates := make(map[string]bool)
	for k, v := range persisted {
		if v {
			mergedStates[k] = true
		}
	}
	for k, v := range liveComment {
		if v {
			mergedStates[k] = true
		}
	}
	if len(items) == 0 {
		items = DefaultWalkthroughCheckboxes()
	}
	out := make([]WalkthroughCheckbox, len(items))
	for i, it := range items {
		k := strings.TrimSpace(it.Key)
		if k == "" {
			k = NormalizeCheckboxKey(it.Label)
		}
		norm := NormalizeCheckboxKey(it.Label)
		checked := it.Checked || mergedStates[k] || (norm != "" && mergedStates[norm])
		mergedStates[k] = checked
		out[i] = WalkthroughCheckbox{Key: k, Label: it.Label, Checked: checked}
	}
	return out, mergedStates
}

// DefaultWalkthroughCheckboxes returns the standard interactive PR checklist shown in the living walkthrough.
func DefaultWalkthroughCheckboxes() []WalkthroughCheckbox {
	return []WalkthroughCheckbox{
		{Key: "review_inline_findings", Label: "Review all inline findings and suggested patches"},
		{Key: "verify_pre_merge_checks", Label: "Confirm custom pre-merge checks and security posture"},
		{Key: "validate_tests_and_edge_cases", Label: "Verify automated test coverage for changed edge cases"},
	}
}

// RenderWalkthroughChecklist renders a collapsible interactive task checklist section.
func RenderWalkthroughChecklist(items []WalkthroughCheckbox) string {
	if len(items) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<details open>\n<summary>✅ Review Checklist (interactive state preserved across pushes)</summary>\n\n")
	for _, it := range items {
		mark := " "
		if it.Checked {
			mark = "x"
		}
		sb.WriteString(fmt.Sprintf("- [%s] %s\n", mark, SanitizeMarkdownComment(it.Label)))
	}
	sb.WriteString("\n</details>\n")
	return sb.String()
}

var (
	mermaidHeaderAllowRe = regexp.MustCompile(`^(sequenceDiagram|flowchart\s+(?:TB|TD|BT|RL|LR)|graph\s+(?:TB|TD|BT|RL|LR)|stateDiagram(?:-v2)?|classDiagram|erDiagram|gitGraph)\b`)
	mermaidBlockStartRe  = regexp.MustCompile(`^(alt|loop|opt|par|critical|rect|break|box|subgraph)\b`)
	mermaidUnsafeRe      = regexp.MustCompile(`(?i)(<script|javascript:|click\s+[^\n]+\s+call\s+)`)
)

// ValidateMermaidSyntax performs deterministic headless syntax and safety validation on a Mermaid block
// before posting to an SCM comment, catching unclosed blocks, malformed brackets, invalid headers, and script sinks.
func ValidateMermaidSyntax(src string) error {
	trimmed := strings.TrimSpace(src)
	if trimmed == "" {
		return errors.New("empty mermaid diagram")
	}
	if mermaidUnsafeRe.MatchString(trimmed) {
		return errors.New("mermaid diagram contains disallowed script or callback directive")
	}

	lines := strings.Split(trimmed, "\n")
	headerFound := false
	blockDepth := 0
	isSequence := false

	for idx, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "%%") {
			continue
		}
		if !headerFound {
			if strings.HasPrefix(line, "```") {
				continue
			}
			if !mermaidHeaderAllowRe.MatchString(line) {
				return fmt.Errorf("line %d: unrecognized mermaid diagram type %q", idx+1, line)
			}
			headerFound = true
			isSequence = strings.HasPrefix(line, "sequenceDiagram")
			continue
		}
		if strings.HasPrefix(line, "```") {
			break
		}

		// Check quote and bracket/brace balance per statement outside quoted strings.
		if err := checkLineDelimiters(idx+1, line, isSequence); err != nil {
			return err
		}

		if mermaidBlockStartRe.MatchString(line) {
			blockDepth++
		} else if line == "end" {
			blockDepth--
			if blockDepth < 0 {
				return fmt.Errorf("line %d: unmatched `end` statement", idx+1)
			}
		}
	}

	if !headerFound {
		return errors.New("missing mermaid diagram header")
	}
	if blockDepth != 0 {
		return fmt.Errorf("unclosed mermaid block(s): remaining depth %d", blockDepth)
	}
	return nil
}

func checkLineDelimiters(lineNum int, line string, isSequence bool) error {
	var stack []byte
	inDoubleQuote := false
	escaped := false

	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			inDoubleQuote = !inDoubleQuote
			continue
		}
		if inDoubleQuote {
			continue
		}
		// Sequence diagram messages (`A->>B: some text (details)`) may contain prose after `:`;
		// only validate structural delimiters on the participant/arrow prefix before `:`.
		if isSequence && ch == ':' {
			break
		}
		switch ch {
		case '(', '[', '{':
			stack = append(stack, ch)
		case ')':
			// Sequence activation shorthand uses `-)` or `--)`
			if isSequence && i > 0 && line[i-1] == '-' {
				continue
			}
			if len(stack) == 0 || stack[len(stack)-1] != '(' {
				return fmt.Errorf("line %d: mismatched `)`", lineNum)
			}
			stack = stack[:len(stack)-1]
		case ']':
			if len(stack) == 0 || stack[len(stack)-1] != '[' {
				return fmt.Errorf("line %d: mismatched `]`", lineNum)
			}
			stack = stack[:len(stack)-1]
		case '}':
			if len(stack) == 0 || stack[len(stack)-1] != '{' {
				return fmt.Errorf("line %d: mismatched `}`", lineNum)
			}
			stack = stack[:len(stack)-1]
		}
	}
	if inDoubleQuote {
		return fmt.Errorf("line %d: unclosed string literal", lineNum)
	}
	if len(stack) > 0 {
		return fmt.Errorf("line %d: unclosed `%c` delimiter", lineNum, stack[len(stack)-1])
	}
	return nil
}

// RenderValidatedMermaidBlock returns a fenced mermaid block when valid, or an explicit diagnostic fallback note.
func RenderValidatedMermaidBlock(src string) (markdown string, valid bool) {
	cleaned := strings.TrimSpace(src)
	if cleaned == "" {
		return "", true
	}
	if err := ValidateMermaidSyntax(cleaned); err != nil {
		return fmt.Sprintf("<details>\n<summary>📐 Sequence Diagram (Validation Skipped)</summary>\n\n_Omitted diagram after headless syntax validation: %s._\n\n</details>\n", SanitizeMarkdownComment(err.Error())), false
	}
	if strings.HasPrefix(cleaned, "```") {
		return cleaned + "\n", true
	}
	return "<details>\n<summary>📐 Sequence & Flow Diagram</summary>\n\n```mermaid\n" + cleaned + "\n```\n\n</details>\n", true
}

// EnforceWalkthroughByteBudget enforces maxBytes (default GitHub 65,536 chars) on a modular sticky comment
// without splitting sticky anti-loop markers, HTML `<details>` tags, or fenced blocks mid-tag.
func EnforceWalkthroughByteBudget(stickyHeader string, modularBlocks []string, footer string, maxBytes int) (body string, truncatedBytes int) {
	if maxBytes <= 0 {
		maxBytes = GitHubCommentMaxBytes
	}
	const truncationNotice = "\n\n> [!NOTE]\n> _Walkthrough truncated deterministically to stay within the 65,536-character GitHub comment budget._"

	joinAll := func(blocks []string) string {
		var parts []string
		if h := strings.TrimSpace(stickyHeader); h != "" {
			parts = append(parts, h)
		}
		for _, b := range blocks {
			if tb := strings.TrimSpace(b); tb != "" {
				parts = append(parts, tb)
			}
		}
		if f := strings.TrimSpace(footer); f != "" {
			parts = append(parts, f)
		}
		return strings.Join(parts, "\n\n")
	}

	full := joinAll(modularBlocks)
	if len(full) <= maxBytes {
		return full, 0
	}

	// Keep the highest-priority header/verdict blocks intact; drop trailing secondary blocks first.
	kept := make([]string, len(modularBlocks))
	copy(kept, modularBlocks)
	for len(kept) > 1 {
		kept = kept[:len(kept)-1]
		cand := joinAll(kept) + truncationNotice
		if len(cand) <= maxBytes {
			return cand, len(full) - len(cand)
		}
	}

	// If even a single remaining block + header/footer exceeds budget, truncate cleanly on line/rune boundary.
	overhead := len(strings.TrimSpace(stickyHeader)) + len(strings.TrimSpace(footer)) + len(truncationNotice) + 4
	avail := maxBytes - overhead
	if avail < 64 {
		// Hard UTF-8 safe cap preserving the anti-loop sticky marker at the top.
		safe := truncateUTF8Safe(full, maxBytes-len(truncationNotice)) + truncationNotice
		if len(safe) > maxBytes {
			safe = truncateUTF8Safe(safe, maxBytes)
		}
		return safe, len(full) - len(safe)
	}

	firstBlock := ""
	if len(kept) > 0 {
		firstBlock = truncateLineSafeMarkdown(kept[0], avail)
	}
	res := joinAll([]string{firstBlock}) + truncationNotice
	if len(res) > maxBytes {
		res = truncateUTF8Safe(res, maxBytes)
	}
	return res, len(full) - len(res)
}

func truncateLineSafeMarkdown(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := truncateUTF8Safe(s, maxBytes)
	if nl := strings.LastIndexByte(cut, '\n'); nl > 0 {
		cut = cut[:nl]
	}
	// Close an open fenced block or details tag if trimmed mid-container.
	if strings.Count(cut, "```")%2 != 0 {
		cut += "\n```"
	}
	if strings.Count(cut, "<details") > strings.Count(cut, "</details>") {
		cut += "\n</details>"
	}
	return strings.TrimSpace(cut)
}

func truncateUTF8Safe(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := s[:maxBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

// LivingWalkthroughManager coordinates Redis distributed locking, optimistic checkbox preservation,
// Mermaid syntax validation, byte-budget enforcement, single-comment PATCH updates, and DB persistence.
type LivingWalkthroughManager struct {
	store WalkthroughStore
	locks limiter.MultiPodLockCoordinator
}

// NewLivingWalkthroughManager builds a LivingWalkthroughManager with distributed lock coordination.
func NewLivingWalkthroughManager(store WalkthroughStore, lock limiter.MultiPodLockCoordinator) *LivingWalkthroughManager {
	if lock == nil {
		lock = limiter.NewRedisDistributedLock(nil, limiter.RedisLockOptions{AllowLocalFallback: true})
	}
	return &LivingWalkthroughManager{store: store, locks: lock}
}

// PublishLivingWalkthrough renders, validates, preserves checkboxes, PATCH-updates a single sticky PR comment,
// and saves an optimistic-versioned snapshot in `walkthrough_documents`.
func (m *LivingWalkthroughManager) PublishLivingWalkthrough(
	ctx context.Context,
	task ExecutionTask,
	sticky StickyCommentPublisher,
	existingID int64,
	stickyHeader string,
	modularBlocks []string,
	footer string,
	sections WalkthroughSections,
) (int64, string, WalkthroughDocumentRecord, error) {
	lockID := uuid.NewString()
	lockKey := fmt.Sprintf("wt:%s:%s:%d", task.WorkspaceID.String(), strings.TrimSpace(task.RepoNamespace), task.PullNumber)
	if m != nil && m.locks != nil && task.RepoNamespace != "" && task.PullNumber > 0 {
		lease, err := m.locks.Acquire(ctx, lockKey, lockID, 20*time.Second)
		if err == nil && lease != nil {
			defer func() {
				relCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = m.locks.Release(relCtx, lease)
			}()
		}
	}

	var persistedCB map[string]bool
	if m != nil && m.store != nil && task.WorkspaceID != uuid.Nil {
		if prev, err := m.store.GetWalkthroughDocument(ctx, task.WorkspaceID, task.RepoNamespace, task.PullNumber); err == nil && prev != nil {
			persistedCB = prev.CheckboxStates
			if existingID == 0 && prev.StickyCommentID > 0 {
				existingID = prev.StickyCommentID
			}
		}
	}

	owner, repoName, hasRepo := splitOwnerRepoPair(task.RepoNamespace)
	var liveCB map[string]bool
	if sticky != nil && hasRepo && task.PullNumber > 0 {
		if bodyReader, ok := sticky.(StickyCommentBodyReader); ok {
			if foundID, liveBody, err := bodyReader.FindStickyIssueComment(ctx, owner, repoName, task.PullNumber, stickyProgressMarker); err == nil && foundID > 0 {
				existingID = foundID
				liveCB = ExtractCheckboxStates(liveBody)
			}
		}
	}

	// Build validated diagram + interactive preserved checkboxes
	blocks := make([]string, 0, len(modularBlocks)+5)
	if sb := strings.TrimSpace(sections.SlopBanner); sb != "" {
		blocks = append(blocks, sb)
	}
	if rb := strings.TrimSpace(sections.RiskBadge); rb != "" {
		blocks = append(blocks, rb)
	}
	blocks = append(blocks, modularBlocks...)
	if pmc := strings.TrimSpace(sections.PreMergeChecks); pmc != "" {
		blocks = append(blocks, pmc)
	}
	if secArch := strings.TrimSpace(sections.SecurityArchReview); secArch != "" {
		blocks = append(blocks, secArch)
	}
	if linked := strings.TrimSpace(sections.LinkedIssues); linked != "" {
		blocks = append(blocks, linked)
	}
	mermaidValid := true
	if diag := strings.TrimSpace(sections.SequenceDiagram); diag != "" {
		renderedDiag, ok := RenderValidatedMermaidBlock(diag)
		mermaidValid = ok
		if renderedDiag != "" {
			blocks = append(blocks, renderedDiag)
		}
	}
	mergedItems, mergedCBMap := MergePreservedCheckboxes(sections.Checklist, persistedCB, liveCB)
	if checklistMD := RenderWalkthroughChecklist(mergedItems); checklistMD != "" {
		blocks = append(blocks, checklistMD)
	}

	finalBody, truncatedBytes := EnforceWalkthroughByteBudget(stickyHeader, blocks, footer, sections.BudgetMaxBytes)
	commentID := existingID
	if sticky != nil && hasRepo && task.PullNumber > 0 {
		if commentID > 0 {
			if err := sticky.UpdateIssueComment(ctx, owner, repoName, commentID, finalBody); err != nil {
				if id, cErr := sticky.CreateIssueComment(ctx, owner, repoName, task.PullNumber, finalBody); cErr == nil {
					commentID = id
				}
			}
		} else {
			if finder, ok := sticky.(StickyCommentFinder); ok {
				if foundID, fErr := finder.FindStickyIssueCommentID(ctx, owner, repoName, task.PullNumber, stickyProgressMarker); fErr == nil && foundID > 0 {
					if uErr := sticky.UpdateIssueComment(ctx, owner, repoName, foundID, finalBody); uErr == nil {
						commentID = foundID
					}
				}
			}
			if commentID == 0 {
				if id, cErr := sticky.CreateIssueComment(ctx, owner, repoName, task.PullNumber, finalBody); cErr == nil {
					commentID = id
				}
			}
		}
	}

	sum := sha256.Sum256([]byte(finalBody))
	rec := WalkthroughDocumentRecord{
		WorkspaceID:       task.WorkspaceID,
		RepoNamespace:     task.RepoNamespace,
		PullNumber:        task.PullNumber,
		Provider:          string(task.Provider),
		StickyCommentID:   commentID,
		ExternalCommentID: fmt.Sprintf("%d", commentID),
		HeadSHA:           task.HeadSHA,
		ContentHash:       hex.EncodeToString(sum[:]),
		MarkdownBody:      finalBody,
		CheckboxStates:    mergedCBMap,
		SectionsJSON: map[string]any{
			"has_slop_banner":          strings.TrimSpace(sections.SlopBanner) != "",
			"has_risk_badge":           strings.TrimSpace(sections.RiskBadge) != "",
			"has_pre_merge_checks":     strings.TrimSpace(sections.PreMergeChecks) != "",
			"has_security_arch_review": strings.TrimSpace(sections.SecurityArchReview) != "",
			"has_sequence_diagram":     strings.TrimSpace(sections.SequenceDiagram) != "",
		},
		MermaidValid:   mermaidValid,
		TruncatedBytes: truncatedBytes,
		UpdatedByLock:  lockID,
		UpdatedAt:      time.Now().UTC(),
	}
	if task.RepositoryID != uuid.Nil {
		repoID := task.RepositoryID
		rec.RepositoryID = &repoID
	}
	if m != nil && m.store != nil && task.WorkspaceID != uuid.Nil {
		if saved, err := m.store.UpsertWalkthroughDocument(ctx, rec); err == nil && saved != nil {
			rec = *saved
		} else if err != nil {
			return commentID, finalBody, rec, err
		}
	}
	return commentID, finalBody, rec, nil
}

func splitOwnerRepoPair(ns string) (string, string, bool) {
	parts := strings.SplitN(strings.TrimSpace(ns), "/", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", false
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}
