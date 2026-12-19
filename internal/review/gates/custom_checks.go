package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/platform/domain/types"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
	"github.com/scandrix/backend/pkg/models"
	"gopkg.in/yaml.v3"
)

// CustomCheckStatus captures read-only AI/deterministic custom pre-merge check verdicts.
type CustomCheckStatus string

const (
	CustomCheckPassed       CustomCheckStatus = "passed"
	CustomCheckWarning      CustomCheckStatus = "warning"
	CustomCheckError        CustomCheckStatus = "error"
	CustomCheckInconclusive CustomCheckStatus = "inconclusive"
)

// CustomCheckDefinition defines one `.scandrix/pre-merge-checks/*.md` or YAML pre-merge rule.
type CustomCheckDefinition struct {
	Name        string   `json:"name" yaml:"name"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
	Mode        GateMode `json:"mode,omitempty" yaml:"mode,omitempty"`
	ApplyTo     []string `json:"apply_to,omitempty" yaml:"apply_to,omitempty"`
	Paths       []string `json:"paths,omitempty" yaml:"paths,omitempty"`
	Criteria    string   `json:"criteria,omitempty" yaml:"criteria,omitempty"`
	SourceFile  string   `json:"source_file,omitempty" yaml:"-"`
}

// CustomCheckOverride records an `[IGNORED]` or `[ACKNOWLEDGED]` developer override on a PR check.
type CustomCheckOverride struct {
	ID             uuid.UUID `json:"id"`
	WorkspaceID    uuid.UUID `json:"workspaceId"`
	RepoNamespace  string    `json:"repoNamespace"`
	PullNumber     int       `json:"pullNumber"`
	CheckName      string    `json:"checkName"`
	OverrideStatus string    `json:"overrideStatus"` // "IGNORED" | "ACKNOWLEDGED"
	Reason         string    `json:"reason,omitempty"`
	Actor          string    `json:"actor"`
	HeadSHA        string    `json:"headSha,omitempty"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// CustomCheckResult describes the read-only evaluation outcome for a single custom check.
type CustomCheckResult struct {
	Name           string            `json:"name"`
	CheckRunName   string            `json:"checkRunName"` // Always "Check / <name>"
	Mode           GateMode          `json:"mode"`
	Status         CustomCheckStatus `json:"status"`
	Ignored        bool              `json:"ignored"`
	OverrideReason string            `json:"overrideReason,omitempty"`
	OverrideActor  string            `json:"overrideActor,omitempty"`
	Reason         string            `json:"reason"`
	SourceFile     string            `json:"sourceFile,omitempty"`
	EvaluatedAt    time.Time         `json:"evaluatedAt"`
}

// CustomCheckJudgeFunc evaluates a natural-language check read-only against PR context.
// It must return passed|warning|error|inconclusive without performing writes.
type CustomCheckJudgeFunc func(ctx context.Context, def CustomCheckDefinition, in CustomCheckInput) (CustomCheckStatus, string, error)

// CustomCheckInput passes read-only PR artifacts for custom pre-merge evaluation.
type CustomCheckInput struct {
	WorkspaceID   uuid.UUID
	RepositoryID  string
	RepoNamespace string
	PullNumber    int
	HeadSHA       string
	Provider      models.SCMProvider
	PRTitle       string
	PRDescription string
	ChangedFiles  []string
	DiffExcerpt   string
	Findings      []models.CodeFinding
}

// CheckOverrideStore persists `pr_check_overrides` (`[IGNORED]`).
type CheckOverrideStore interface {
	UpsertOverride(ctx context.Context, o CustomCheckOverride) error
	ListOverrides(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (map[string]CustomCheckOverride, error)
}

// PostgresCheckOverrideStore implements CheckOverrideStore inside `ExecWithTenant`.
type PostgresCheckOverrideStore struct {
	client *database.Client
}

// NewPostgresCheckOverrideStore constructs a Postgres-backed CheckOverrideStore.
func NewPostgresCheckOverrideStore(client *database.Client) *PostgresCheckOverrideStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PostgresCheckOverrideStore{client: client}
}

func (s *PostgresCheckOverrideStore) UpsertOverride(ctx context.Context, o CustomCheckOverride) error {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil
	}
	if o.WorkspaceID == uuid.Nil {
		return errors.New("workspace_id is required for check override")
	}
	if o.OverrideStatus == "" {
		o.OverrideStatus = "IGNORED"
	}
	return s.client.ExecWithTenant(ctx, o.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.pr_check_overrides (
				workspace_id, repo_namespace, pull_number, check_name,
				override_status, reason, actor, head_sha, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())
			ON CONFLICT (workspace_id, repo_namespace, pull_number, check_name) DO UPDATE SET
				override_status = EXCLUDED.override_status,
				reason = EXCLUDED.reason,
				actor = EXCLUDED.actor,
				head_sha = EXCLUDED.head_sha,
				updated_at = now()
		`, o.WorkspaceID, strings.TrimSpace(o.RepoNamespace), o.PullNumber, strings.TrimSpace(o.CheckName),
			o.OverrideStatus, strings.TrimSpace(o.Reason), strings.TrimSpace(o.Actor), strings.TrimSpace(o.HeadSHA))
		return err
	})
}

func (s *PostgresCheckOverrideStore) ListOverrides(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (map[string]CustomCheckOverride, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return map[string]CustomCheckOverride{}, nil
	}
	out := make(map[string]CustomCheckOverride)
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, workspace_id, repo_namespace, pull_number, check_name,
			       override_status, reason, actor, head_sha, updated_at
			FROM public.pr_check_overrides
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3
		`, wsID, strings.TrimSpace(repoNS), prNumber)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var r CustomCheckOverride
			if scanErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.RepoNamespace, &r.PullNumber, &r.CheckName,
				&r.OverrideStatus, &r.Reason, &r.Actor, &r.HeadSHA, &r.UpdatedAt); scanErr != nil {
				return scanErr
			}
			out[strings.ToLower(strings.TrimSpace(r.CheckName))] = r
		}
		return rows.Err()
	})
	return out, err
}

// MemCheckOverrideStore provides thread-safe in-memory `[IGNORED]` overrides for tests.
type MemCheckOverrideStore struct {
	mu    sync.RWMutex
	items map[string]CustomCheckOverride
}

func NewMemCheckOverrideStore() *MemCheckOverrideStore {
	return &MemCheckOverrideStore{items: make(map[string]CustomCheckOverride)}
}

func (m *MemCheckOverrideStore) UpsertOverride(_ context.Context, o CustomCheckOverride) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.OverrideStatus == "" {
		o.OverrideStatus = "IGNORED"
	}
	o.ID = uuid.New()
	o.UpdatedAt = time.Now().UTC()
	key := fmt.Sprintf("%s|%s|%d|%s", o.WorkspaceID.String(), strings.TrimSpace(o.RepoNamespace), o.PullNumber, strings.ToLower(strings.TrimSpace(o.CheckName)))
	m.items[key] = o
	return nil
}

func (m *MemCheckOverrideStore) ListOverrides(_ context.Context, wsID uuid.UUID, repoNS string, prNumber int) (map[string]CustomCheckOverride, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	prefix := fmt.Sprintf("%s|%s|%d|", wsID.String(), strings.TrimSpace(repoNS), prNumber)
	out := make(map[string]CustomCheckOverride)
	for k, v := range m.items {
		if strings.HasPrefix(k, prefix) {
			out[strings.ToLower(strings.TrimSpace(v.CheckName))] = v
		}
	}
	return out, nil
}

var ignoreCheckDirectiveRe = regexp.MustCompile(`(?im)\[IGNORED\]\s*([a-zA-Z0-9_.\- /]+?)(?:\s*:\s*|\s+-\s+|\s+reason\s*=\s*|$)(.*)$`)

// ParseCheckOverrideComment parses `[IGNORED] <check-name>: <reason>` directives from PR comments.
func ParseCheckOverrideComment(body string) (checkName, reason string, ok bool) {
	m := ignoreCheckDirectiveRe.FindStringSubmatch(body)
	if len(m) < 2 {
		return "", "", false
	}
	name := strings.TrimSpace(m[1])
	if name == "" {
		return "", "", false
	}
	var rsn string
	if len(m) > 2 {
		rsn = strings.TrimSpace(m[2])
	}
	return name, rsn, true
}

// ParseCustomCheckFiles discovers and parses `.scandrix/pre-merge-checks/*.md` and `*.{yaml,yml}` definitions.
func ParseCustomCheckFiles(files map[string][]byte) ([]CustomCheckDefinition, error) {
	var out []CustomCheckDefinition
	for relPath, raw := range files {
		clean := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(relPath), "./"))
		if !strings.HasPrefix(clean, ".scandrix/pre-merge-checks/") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(clean))
		base := strings.TrimSuffix(filepath.Base(clean), ext)
		switch ext {
		case ".md":
			def, err := parseMarkdownPreMergeCheck(clean, base, string(raw))
			if err != nil {
				return nil, err
			}
			out = append(out, def)
		case ".yaml", ".yml":
			var wrapper struct {
				Checks []CustomCheckDefinition `yaml:"checks"`
			}
			_ = yaml.Unmarshal(raw, &wrapper)
			if len(wrapper.Checks) > 0 {
				for _, c := range wrapper.Checks {
					if c.Name == "" {
						c.Name = base
					}
					c.SourceFile = clean
					c.Mode = normalizeMode(c.Mode)
					out = append(out, c)
				}
				continue
			}
			var single CustomCheckDefinition
			if err := yaml.Unmarshal(raw, &single); err != nil {
				return nil, fmt.Errorf("parse %s: %w", clean, err)
			}
			if single.Name == "" {
				single.Name = base
			}
			single.SourceFile = clean
			single.Mode = normalizeMode(single.Mode)
			out = append(out, single)
		}
	}
	return out, nil
}

func parseMarkdownPreMergeCheck(filePath, defaultName, content string) (CustomCheckDefinition, error) {
	def := CustomCheckDefinition{
		Name:       defaultName,
		Mode:       ModeWarn,
		SourceFile: filePath,
	}
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "---") {
		rest := strings.TrimPrefix(trimmed, "---")
		if end := strings.Index(rest, "\n---"); end >= 0 {
			front := rest[:end]
			body := strings.TrimSpace(rest[end+4:])
			if err := yaml.Unmarshal([]byte(front), &def); err != nil {
				return def, fmt.Errorf("parse markdown frontmatter %s: %w", filePath, err)
			}
			if def.Name == "" {
				def.Name = defaultName
			}
			if strings.TrimSpace(def.Criteria) == "" {
				def.Criteria = body
			}
			def.Mode = normalizeMode(def.Mode)
			return def, nil
		}
	}
	def.Criteria = trimmed
	return def, nil
}

// EvaluateCustomChecks runs read-only custom pre-merge checks against PR files/findings, applying `[IGNORED]` overrides
// and creating per-check SCM Check Runs (`Check / <name>`).
func (e *Engine) EvaluateCustomChecks(
	ctx context.Context,
	defs []CustomCheckDefinition,
	in CustomCheckInput,
	overrides CheckOverrideStore,
	judge CustomCheckJudgeFunc,
	authTokenFn func(ctx context.Context, gIn GateInput) string,
) ([]CustomCheckResult, error) {
	now := e.now()
	var overrideMap map[string]CustomCheckOverride
	if overrides != nil && in.WorkspaceID != uuid.Nil {
		m, err := overrides.ListOverrides(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber)
		if err != nil {
			return nil, fmt.Errorf("load check overrides: %w", err)
		}
		overrideMap = m
	}

	results := make([]CustomCheckResult, 0, len(defs))
	for _, def := range defs {
		name := strings.TrimSpace(def.Name)
		if name == "" {
			continue
		}
		mode := normalizeMode(def.Mode)
		res := CustomCheckResult{
			Name:         name,
			CheckRunName: "Check / " + name,
			Mode:         mode,
			SourceFile:   def.SourceFile,
			EvaluatedAt:  now,
		}

		// 1. Check `[IGNORED]` override first
		if ov, ok := overrideMap[strings.ToLower(name)]; ok && ov.OverrideStatus == "IGNORED" {
			res.Status = CustomCheckPassed
			res.Ignored = true
			res.OverrideActor = ov.Actor
			res.OverrideReason = ov.Reason
			res.Reason = fmt.Sprintf("[IGNORED] overridden by @%s (%s)", ov.Actor, firstNonEmptyString(ov.Reason, "explicit PR override"))
			results = append(results, res)
			e.publishCustomCheckRun(ctx, in, res, authTokenFn)
			continue
		}

		// 2. Scope filtering via apply_to / paths globs
		globs := append([]string{}, def.ApplyTo...)
		globs = append(globs, def.Paths...)
		if len(globs) > 0 && !matchesAnyPathGlob(in.ChangedFiles, globs) {
			res.Status = CustomCheckPassed
			res.Reason = "no changed files matched check path scope"
			results = append(results, res)
			e.publishCustomCheckRun(ctx, in, res, authTokenFn)
			continue
		}

		// 3. Evaluate read-only criterion (deterministic builtin predicates first, then LLM judge, else inconclusive)
		st, reason := evaluateCustomCheckReadOnly(ctx, def, in, judge)
		res.Status = st
		res.Reason = reason
		results = append(results, res)
		e.publishCustomCheckRun(ctx, in, res, authTokenFn)
	}
	return results, nil
}

func evaluateCustomCheckReadOnly(
	ctx context.Context,
	def CustomCheckDefinition,
	in CustomCheckInput,
	judge CustomCheckJudgeFunc,
) (CustomCheckStatus, string) {
	if judge != nil {
		st, reason, err := judge(ctx, def, in)
		if err != nil {
			return CustomCheckInconclusive, "evaluation failed safely as inconclusive: " + err.Error()
		}
		switch st {
		case CustomCheckPassed, CustomCheckWarning, CustomCheckError, CustomCheckInconclusive:
			return st, reason
		default:
			return CustomCheckInconclusive, "unrecognized check status from judge"
		}
	}

	// Deterministic built-in read-only rules for tests/policy predicates without fabricating AI judgment
	critLow := strings.ToLower(strings.TrimSpace(def.Criteria))
	if critLow == "" {
		return CustomCheckInconclusive, "inconclusive: check criteria empty"
	}
	if strings.Contains(critLow, "must have unit tests") || strings.Contains(critLow, "include tests") {
		hasTest := false
		for _, f := range in.ChangedFiles {
			low := strings.ToLower(f)
			if strings.Contains(low, "_test.") || strings.Contains(low, ".test.") || strings.Contains(low, ".spec.") {
				hasTest = true
				break
			}
		}
		if hasTest {
			return CustomCheckPassed, "detected accompanying test file changes in diff"
		}
		if normalizeMode(def.Mode) == ModeEnforce {
			return CustomCheckError, "missing automated test file changes in pull request"
		}
		return CustomCheckWarning, "no test file modifications detected"
	}
	if strings.Contains(critLow, "zero critical") || strings.Contains(critLow, "no critical or high findings") {
		crit, high := countFindingsBySeverity(in.Findings)
		if crit == 0 && high == 0 {
			return CustomCheckPassed, "zero critical/high findings observed"
		}
		if normalizeMode(def.Mode) == ModeEnforce {
			return CustomCheckError, fmt.Sprintf("observed %d critical and %d high finding(s)", crit, high)
		}
		return CustomCheckWarning, fmt.Sprintf("observed %d critical and %d high finding(s)", crit, high)
	}

	// Natural-language AI criteria with no LLM judge attached MUST report inconclusive honestly.
	return CustomCheckInconclusive, "no_llm_judge_configured: natural-language criteria requires connected model evaluation"
}

func (e *Engine) publishCustomCheckRun(
	ctx context.Context,
	in CustomCheckInput,
	res CustomCheckResult,
	authTokenFn func(ctx context.Context, gIn GateInput) string,
) {
	if e == nil || e.publisher == nil || strings.TrimSpace(in.RepoNamespace) == "" || strings.TrimSpace(in.HeadSHA) == "" {
		return
	}
	concl := "neutral"
	switch res.Status {
	case CustomCheckPassed:
		concl = "success"
	case CustomCheckError:
		if res.Mode == ModeEnforce && !res.Ignored {
			concl = "failure"
		}
	}
	pub, ok := e.publisher.(*SCMCheckPublisher)
	if !ok || pub == nil {
		return
	}
	owner, repo := splitOwnerRepo(in.RepoNamespace)
	gIn := GateInput{
		WorkspaceID:   in.WorkspaceID,
		RepositoryID:  in.RepositoryID,
		RepoNamespace: in.RepoNamespace,
		PullNumber:    in.PullNumber,
		HeadSHA:       in.HeadSHA,
		Provider:      in.Provider,
	}
	token := ""
	if authTokenFn != nil {
		token = authTokenFn(ctx, gIn)
	}
	if in.Provider == models.ProviderGitHub && pub.githubChecks != nil && owner != "" && repo != "" {
		orgData := types.OrganizationAndTeamData{OrganizationID: in.WorkspaceID.String(), AuthToken: token}
		title := fmt.Sprintf("%s: %s", res.CheckRunName, strings.ToUpper(string(res.Status)))
		if res.Ignored {
			title = fmt.Sprintf("%s: IGNORED", res.CheckRunName)
		}
		_, _ = pub.githubChecks.CreateCheckRun(ctx, orgData, platformgithub.CreateCheckRunParams{
			Owner:      owner,
			Repo:       repo,
			Name:       res.CheckRunName,
			HeadSHA:    in.HeadSHA,
			Status:     platformgithub.CheckStatusCompleted,
			StartedAt:  res.EvaluatedAt,
			ExternalID: fmt.Sprintf("custom-check:%s:%d:%s:%s", in.RepositoryID, in.PullNumber, in.HeadSHA, res.Name),
			Output: &platformgithub.CheckRunOutput{
				Title:   title,
				Summary: res.Reason,
			},
		})
		_ = concl
	} else if pub.statusPoster != nil {
		_ = pub.statusPoster.PublishCommitStatus(ctx, in.Provider, in.RepoNamespace, in.HeadSHA, mapGenericState(concl), res.CheckRunName, res.Reason)
	}
}

// RenderCustomChecksMarkdown formats custom check results cleanly for the PR summary card.
func RenderCustomChecksMarkdown(checks []CustomCheckResult) string {
	if len(checks) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<details>\n<summary>🛡️ Custom Pre-Merge Checks (" + fmt.Sprintf("%d", len(checks)) + ")</summary>\n\n")
	sb.WriteString("| Check | Outcome | Details |\n|---|---|---|\n")
	for _, c := range checks {
		label := string(c.Status)
		if c.Ignored {
			label = "IGNORED"
		}
		sb.WriteString(fmt.Sprintf("| `%s` | `%s` | %s |\n", c.CheckRunName, label, c.Reason))
	}
	sb.WriteString("\n</details>\n")
	return sb.String()
}

func matchesAnyPathGlob(files, globs []string) bool {
	for _, f := range files {
		cleanFile := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(f), "./"), "/")
		for _, g := range globs {
			if utils.MatchDoublestarGlob(strings.TrimSpace(g), cleanFile) {
				return true
			}
		}
	}
	return false
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

var _ = json.Marshal
