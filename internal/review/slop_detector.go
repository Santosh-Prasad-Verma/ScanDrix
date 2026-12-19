package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/internal/review/diff"
)

// SlopClassifierFunc runs an optional fast LLM classification check on PR metadata and condensed diff.
type SlopClassifierFunc func(ctx context.Context, prompt string) (detected bool, confidence float64, reason string, err error)

// PRLabelManager adds or removes an auto-clearing PR label (e.g. `needs-human-review`).
type PRLabelManager interface {
	AddPRLabels(ctx context.Context, owner, repo string, pullNumber int, labels []string) error
	RemovePRLabel(ctx context.Context, owner, repo string, pullNumber int, label string) error
}

// SlopSignal records one measured heuristic or classifier indicator contributing to a slop decision.
type SlopSignal struct {
	Name   string  `json:"name"`
	Weight float64 `json:"weight"`
	Detail string  `json:"detail"`
}

// SlopDetectionConfig controls non-blocking slop evaluation and optional PR label syncing.
type SlopDetectionConfig struct {
	Enabled          bool
	Threshold        float64
	MaintainerExempt bool
	LabelName        string
	EnableLabelSync  bool
}

// SlopAssessment captures the persisted result of `pr_slop_assessments`.
type SlopAssessment struct {
	ID             uuid.UUID    `json:"id"`
	WorkspaceID    uuid.UUID    `json:"workspaceId"`
	ReviewID       *uuid.UUID   `json:"reviewId,omitempty"`
	RepoNamespace  string       `json:"repoNamespace"`
	PullNumber     int          `json:"pullNumber"`
	HeadSHA        string       `json:"headSha"`
	AuthorUsername string       `json:"authorUsername"`
	ExemptReason   string       `json:"exemptReason,omitempty"`
	SlopDetected   bool         `json:"slopDetected"`
	Confidence     *float64     `json:"confidence"`
	Signals        []SlopSignal `json:"signals"`
	BannerMarkdown string       `json:"bannerMarkdown,omitempty"`
	LabelName      string       `json:"labelName,omitempty"`
	LabelApplied   bool         `json:"labelApplied"`
	Unavailable    []string     `json:"unavailable,omitempty"`
	UpdatedAt      time.Time    `json:"updatedAt"`
}

// SlopStore persists and retrieves `pr_slop_assessments` under tenant RLS.
type SlopStore interface {
	SaveAssessment(ctx context.Context, a SlopAssessment) (*SlopAssessment, error)
	GetLatestForPR(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (*SlopAssessment, error)
}

// PostgresSlopStore implements SlopStore using `ExecWithTenant`.
type PostgresSlopStore struct {
	client *database.Client
}

// NewPostgresSlopStore creates a Postgres-backed SlopStore.
func NewPostgresSlopStore(client *database.Client) *PostgresSlopStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PostgresSlopStore{client: client}
}

func (s *PostgresSlopStore) SaveAssessment(ctx context.Context, a SlopAssessment) (*SlopAssessment, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &a, nil
	}
	if a.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required for slop assessment")
	}
	sigRaw, _ := json.Marshal(a.Signals)
	var saved SlopAssessment
	var outSig []byte
	err := s.client.ExecWithTenant(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.pr_slop_assessments (
				workspace_id, review_id, repo_namespace, pull_number, head_sha,
				author_username, exempt_reason, slop_detected, confidence, signals_json,
				banner_markdown, label_name, label_applied, updated_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9, $10::jsonb,
				$11, $12, $13, now()
			)
			ON CONFLICT (workspace_id, repo_namespace, pull_number, head_sha) DO UPDATE SET
				review_id = COALESCE(EXCLUDED.review_id, public.pr_slop_assessments.review_id),
				author_username = EXCLUDED.author_username,
				exempt_reason = EXCLUDED.exempt_reason,
				slop_detected = EXCLUDED.slop_detected,
				confidence = EXCLUDED.confidence,
				signals_json = EXCLUDED.signals_json,
				banner_markdown = EXCLUDED.banner_markdown,
				label_name = EXCLUDED.label_name,
				label_applied = EXCLUDED.label_applied,
				updated_at = now()
			RETURNING id, workspace_id, review_id, repo_namespace, pull_number, head_sha,
			          author_username, exempt_reason, slop_detected, confidence, signals_json,
			          banner_markdown, label_name, label_applied, updated_at
		`, a.WorkspaceID, a.ReviewID, strings.TrimSpace(a.RepoNamespace), a.PullNumber, strings.TrimSpace(a.HeadSHA),
			strings.TrimSpace(a.AuthorUsername), a.ExemptReason, a.SlopDetected, a.Confidence, string(sigRaw),
			a.BannerMarkdown, a.LabelName, a.LabelApplied,
		).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.ReviewID, &saved.RepoNamespace, &saved.PullNumber, &saved.HeadSHA,
			&saved.AuthorUsername, &saved.ExemptReason, &saved.SlopDetected, &saved.Confidence, &outSig,
			&saved.BannerMarkdown, &saved.LabelName, &saved.LabelApplied, &saved.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	if len(outSig) > 0 {
		_ = json.Unmarshal(outSig, &saved.Signals)
	}
	return &saved, nil
}

func (s *PostgresSlopStore) GetLatestForPR(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (*SlopAssessment, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return nil, nil
	}
	var out SlopAssessment
	var found bool
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var sigRaw []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, review_id, repo_namespace, pull_number, head_sha,
			       author_username, exempt_reason, slop_detected, confidence, signals_json,
			       banner_markdown, label_name, label_applied, updated_at
			FROM public.pr_slop_assessments
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3
			ORDER BY updated_at DESC
			LIMIT 1
		`, wsID, strings.TrimSpace(repoNS), prNumber).Scan(
			&out.ID, &out.WorkspaceID, &out.ReviewID, &out.RepoNamespace, &out.PullNumber, &out.HeadSHA,
			&out.AuthorUsername, &out.ExemptReason, &out.SlopDetected, &out.Confidence, &sigRaw,
			&out.BannerMarkdown, &out.LabelName, &out.LabelApplied, &out.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		_ = json.Unmarshal(sigRaw, &out.Signals)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

var (
	placeholderLineRe = regexp.MustCompile(`(?i)(?:panic\(\s*"(?:unimplemented|todo|placeholder)"|throw\s+new\s+Error\(\s*['"](?:not\s+implemented|todo)['"]|raise\s+NotImplementedError\b|#\s*TODO:\s*implement\b|//\s*TODO:\s*implement\b|FIXME:\s*stub\b)`)
	identTokenRe      = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]{2,}`)
	commentLineRe     = regexp.MustCompile(`^\s*(?://|#|/\*|\*|\*/|<!--)`)
)

// EvaluateSlop analyzes deterministic heuristics and optional fast LLM classification for low-quality PR slop.
// It explicitly records exempt reasons or `unavailable` classifier telemetry rather than synthesizing scores.
func EvaluateSlop(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	cfg SlopDetectionConfig,
	store SlopStore,
	labels PRLabelManager,
	classifier SlopClassifierFunc,
) (*SlopAssessment, error) {
	threshold := cfg.Threshold
	if threshold <= 0 || threshold > 1 {
		threshold = 0.65
	}
	labelName := strings.TrimSpace(cfg.LabelName)
	if labelName == "" {
		labelName = "needs-human-review"
	}

	assessment := &SlopAssessment{
		WorkspaceID:    task.WorkspaceID,
		RepoNamespace:  strings.TrimSpace(task.RepoNamespace),
		PullNumber:     task.PullNumber,
		HeadSHA:        strings.TrimSpace(task.HeadSHA),
		AuthorUsername: strings.TrimSpace(task.Author),
		LabelName:      labelName,
		Signals:        []SlopSignal{},
		UpdatedAt:      time.Now().UTC(),
	}
	if task.ReviewID != uuid.Nil {
		rid := task.ReviewID
		assessment.ReviewID = &rid
	}

	var prevLabelApplied bool
	if store != nil && task.WorkspaceID != uuid.Nil {
		if prev, err := store.GetLatestForPR(ctx, task.WorkspaceID, task.RepoNamespace, task.PullNumber); err == nil && prev != nil {
			prevLabelApplied = prev.LabelApplied
		}
	}

	// Bot and maintainer exemptions skip scoring and auto-clear any stale label if present.
	switch {
	case commands.IsBotAuthor(task.Author):
		assessment.ExemptReason = "bot_exempt"
	case cfg.MaintainerExempt:
		assessment.ExemptReason = "maintainer_exempt"
	}
	if assessment.ExemptReason != "" {
		if prevLabelApplied && cfg.EnableLabelSync && labels != nil {
			if owner, repo, ok := splitOwnerRepoPair(task.RepoNamespace); ok {
				_ = labels.RemovePRLabel(ctx, owner, repo, task.PullNumber, labelName)
			}
		}
		if store != nil && task.WorkspaceID != uuid.Nil {
			return store.SaveAssessment(ctx, *assessment)
		}
		return assessment, nil
	}

	if len(patches) == 0 {
		assessment.Unavailable = append(assessment.Unavailable, "slop_confidence:insufficient_data")
		return assessment, nil
	}

	score := 0.0
	addSignal := func(name string, weight float64, detail string) {
		assessment.Signals = append(assessment.Signals, SlopSignal{
			Name:   name,
			Weight: math.Round(weight*100) / 100,
			Detail: detail,
		})
		score += weight
	}

	// 1. Placeholder / stubbed AST & symbol hallucinations across added lines
	placeholderHits := 0
	addedLines := 0
	commentLines := 0
	normalizedAdded := make(map[string]int)
	duplicateAdded := 0
	diffTokens := make(map[string]struct{})

	for _, p := range patches {
		for _, tok := range extractWordTokens(p.NewPath) {
			diffTokens[tok] = struct{}{}
		}
		for _, h := range p.Hunks {
			for _, ln := range h.Lines {
				if ln.Type != diff.LineAddition {
					continue
				}
				addedLines++
				trimmed := strings.TrimSpace(ln.Content)
				if trimmed == "" || len(trimmed) <= 2 {
					continue
				}
				if commentLineRe.MatchString(trimmed) {
					commentLines++
				}
				if placeholderLineRe.MatchString(trimmed) {
					placeholderHits++
				}
				if len(trimmed) >= 18 {
					normalizedAdded[trimmed]++
					if normalizedAdded[trimmed] == 2 {
						duplicateAdded++
					}
				}
				for _, tok := range extractWordTokens(trimmed) {
					diffTokens[tok] = struct{}{}
				}
			}
		}
	}

	if placeholderHits >= 2 {
		addSignal("unresolved_stub_symbols", 0.35, fmt.Sprintf("detected %d unimplemented/placeholder stubs in added code", placeholderHits))
	} else if placeholderHits == 1 && addedLines >= 15 {
		addSignal("unresolved_stub_symbols", 0.15, "detected unimplemented placeholder marker in diff")
	}

	// 2. Repetitive / bloated AI comment or copy-paste density
	if addedLines >= 25 && duplicateAdded >= 4 && float64(duplicateAdded)/float64(addedLines) >= 0.12 {
		addSignal("repetitive_boilerplate_density", 0.30, fmt.Sprintf("%d duplicated non-trivial lines across %d added lines", duplicateAdded, addedLines))
	}
	codeLines := addedLines - commentLines
	if addedLines >= 30 && codeLines > 0 && commentLines > codeLines*2 {
		addSignal("excessive_comment_to_code_ratio", 0.20, fmt.Sprintf("comment lines (%d) exceed 2x code lines (%d)", commentLines, codeLines))
	}

	// 3. Diff-to-intent cohesion check across title + custom/description metadata
	intentText := strings.TrimSpace(task.Title)
	if len(patches) >= 3 && addedLines >= 20 && len(intentText) >= 12 {
		intentTokens := extractWordTokens(intentText)
		if len(intentTokens) >= 2 {
			matches := 0
			for _, tok := range intentTokens {
				if _, ok := diffTokens[tok]; ok {
					matches++
				}
			}
			overlap := float64(matches) / float64(len(intentTokens))
			if overlap < 0.08 {
				addSignal("diff_to_intent_mismatch", 0.35, fmt.Sprintf("PR description/title vocabulary has %.0f%% overlap across %d modified files", overlap*100, len(patches)))
			}
		}
	}

	// 4. Optional fast classifier pass when gray-zone deterministic signals exist
	if classifier != nil && score >= 0.20 {
		prompt := buildSlopClassifierPrompt(task, patches, assessment.Signals)
		llmDetected, llmConf, reason, err := classifier(ctx, prompt)
		if err != nil {
			assessment.Unavailable = append(assessment.Unavailable, "slop_llm_classifier:error")
		} else if llmDetected {
			addSignal("llm_quality_classifier", math.Max(0.25, llmConf*0.4), reason)
		}
	}

	bounded := math.Min(1.0, math.Round(score*1000)/1000)
	assessment.Confidence = &bounded
	assessment.SlopDetected = bounded >= threshold
	if assessment.SlopDetected {
		assessment.BannerMarkdown = renderNonBlockingSlopBanner(assessment)
	}

	// Non-blocking auto-clearing label reconciliation
	if cfg.EnableLabelSync && labels != nil {
		if owner, repo, ok := splitOwnerRepoPair(task.RepoNamespace); ok {
			if assessment.SlopDetected {
				if err := labels.AddPRLabels(ctx, owner, repo, task.PullNumber, []string{labelName}); err == nil {
					assessment.LabelApplied = true
				}
			} else if prevLabelApplied {
				if err := labels.RemovePRLabel(ctx, owner, repo, task.PullNumber, labelName); err == nil {
					assessment.LabelApplied = false
				}
			}
		}
	}

	if store != nil && task.WorkspaceID != uuid.Nil {
		return store.SaveAssessment(ctx, *assessment)
	}
	return assessment, nil
}

func renderNonBlockingSlopBanner(a *SlopAssessment) string {
	if a == nil || !a.SlopDetected {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("> [!WARNING]\n")
	confTxt := "measured"
	if a.Confidence != nil {
		confTxt = fmt.Sprintf("%.0f%%", (*a.Confidence)*100)
	}
	sb.WriteString(fmt.Sprintf("> **Low-Signal / Unverified Diff Notice (Non-Blocking · Confidence: %s)**\n>\n", confTxt))
	sb.WriteString("> ScanDrix detected quality signals suggesting extra human scrutiny before merging (this notice never blocks merge by itself):\n")
	for _, sig := range a.Signals {
		sb.WriteString(fmt.Sprintf("> - `%s` (+%.2f): %s\n", SanitizeMarkdownComment(sig.Name), sig.Weight, SanitizeMarkdownComment(sig.Detail)))
	}
	if a.LabelApplied && a.LabelName != "" {
		sb.WriteString(fmt.Sprintf(">\n> Applied auto-clearing label `%s` until follow-up commits address these signals.\n", SanitizeMarkdownComment(a.LabelName)))
	}
	return sb.String()
}

func buildSlopClassifierPrompt(task ExecutionTask, patches []*diff.FilePatch, signals []SlopSignal) string {
	var paths []string
	for i, p := range patches {
		if i >= 12 {
			break
		}
		paths = append(paths, p.NewPath)
	}
	return fmt.Sprintf(
		"Evaluate if PR #%d (%q) exhibits low-signal automated slop or unimplemented stubs across files %s. Prior heuristic signals: %d.",
		task.PullNumber, task.Title, strings.Join(paths, ", "), len(signals),
	)
}

var slopStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true,
	"this": true, "from": true, "into": true, "fix": true, "add": true,
	"update": true, "chore": true, "feat": true, "src": true, "pkg": true,
	"var": true, "const": true, "func": true, "return": true, "true": true, "false": true,
}

func extractWordTokens(text string) []string {
	raw := identTokenRe.FindAllString(text, -1)
	seen := make(map[string]struct{}, len(raw))
	var out []string
	for _, w := range raw {
		// split camelCase words lightly and lowercase
		low := strings.ToLower(w)
		if len(low) < 3 || slopStopwords[low] {
			continue
		}
		if _, ok := seen[low]; !ok {
			seen[low] = struct{}{}
			out = append(out, low)
		}
	}
	return out
}
