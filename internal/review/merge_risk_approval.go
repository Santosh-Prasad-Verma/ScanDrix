package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
	"github.com/scandrix/backend/pkg/models"
)

// RiskLevel ranks whole-PR merge risk monotonically.
type RiskLevel string

const (
	RiskLow         RiskLevel = "low"
	RiskMedium      RiskLevel = "medium"
	RiskHigh        RiskLevel = "high"
	RiskCritical    RiskLevel = "critical"
	RiskUnavailable RiskLevel = "unavailable"
)

func riskRank(r RiskLevel) int {
	switch strings.ToLower(strings.TrimSpace(string(r))) {
	case string(RiskLow):
		return 1
	case string(RiskMedium):
		return 2
	case string(RiskHigh):
		return 3
	case string(RiskCritical):
		return 4
	default:
		return 5 // unknown / unavailable treated fail-closed
	}
}

// MergeRiskOverrideRule defines a team + path strictest-match override rule from workspace/repo config.
type MergeRiskOverrideRule struct {
	Name             string    `json:"name" yaml:"name"`
	Team             string    `json:"team,omitempty" yaml:"team,omitempty"`
	Paths            []string  `json:"paths,omitempty" yaml:"paths,omitempty"`
	MinimumRisk      RiskLevel `json:"minimum_risk,omitempty" yaml:"minimum_risk,omitempty"`
	MaxAllowedRisk   RiskLevel `json:"max_allowed_risk,omitempty" yaml:"max_allowed_risk,omitempty"`
	BlockAutoApprove bool      `json:"block_auto_approve,omitempty" yaml:"block_auto_approve,omitempty"`
}

// MergeRiskPolicyConfig groups `merge_risk_instructions` and strictest-match `overrides`.
type MergeRiskPolicyConfig struct {
	Enabled                  bool
	Instructions             string
	SecurityRiskInstructions string
	AutoApproveEnabled       bool
	MaxAutoApproveRisk       RiskLevel
	Overrides                []MergeRiskOverrideRule
}

// MergeRiskInput aggregates Reconcile-stage evidence for whole-PR merge risk & 5-gate approval.
type MergeRiskInput struct {
	WorkspaceID              uuid.UUID
	ReviewID                 uuid.UUID
	RepoNamespace            string
	PullNumber               int
	HeadSHA                  string
	Author                   string
	AuthorTeams              []string
	IsDraft                  bool
	DryRun                   bool
	AISynthesisFailed        bool
	LowCoverage              bool
	FileListTruncated        bool
	Patches                  []*diff.FilePatch
	ChangedFiles             []string
	Findings                 []models.CodeFinding
	CustomCheckResults       []gates.CustomCheckResult
	BlastRadiusScore         *float64
	ExternalSecurityRisk     RiskLevel
	SecurityRiskInstructions string
	SandboxTestsPassed       *bool
	SandboxUnavailable       bool
	SlopAssessment           *SlopAssessment
	PriorBlockingRevID       int64
	Superseded               bool
}

// MergeRiskFactor captures one measured contributor to whole-PR risk.
type MergeRiskFactor struct {
	Name   string `json:"name"`
	Impact string `json:"impact"`
	Detail string `json:"detail"`
}

// MergeRiskAssessment mirrors `public.pr_risk_assessments`.
type MergeRiskAssessment struct {
	ID                  uuid.UUID         `json:"id"`
	WorkspaceID         uuid.UUID         `json:"workspaceId"`
	ReviewID            *uuid.UUID        `json:"reviewId,omitempty"`
	RepoNamespace       string            `json:"repoNamespace"`
	PullNumber          int               `json:"pullNumber"`
	HeadSHA             string            `json:"headSha"`
	RiskLevel           RiskLevel         `json:"riskLevel"`
	RiskScore           *int              `json:"riskScore"`
	SecurityRisk        RiskLevel         `json:"securityRisk"`
	InstructionsApplied string            `json:"instructionsApplied,omitempty"`
	Factors             []MergeRiskFactor `json:"factors"`
	MatchedOverrides    []string          `json:"matchedOverrides"`
	EffectiveThreshold  RiskLevel         `json:"effectiveThreshold"`
	OverrideBlocksAuto  bool              `json:"overrideBlocksAuto"`
	FileListTruncated   bool              `json:"fileListTruncated"`
	FailClosedReason    string            `json:"failClosedReason,omitempty"`
	EvaluatedAt         time.Time         `json:"evaluatedAt"`
}

// ApprovalAction defines the canonical 5-gate state machine verdicts.
type ApprovalAction string

const (
	ActionApprove        ApprovalAction = "APPROVE"
	ActionRequestChanges ApprovalAction = "REQUEST_CHANGES"
	ActionDismiss        ApprovalAction = "DISMISS"
	ActionComment        ApprovalAction = "COMMENT"
	ActionWithheld       ApprovalAction = "WITHHELD"
)

// ApprovalGateResult records the individual pass/fail verdict of one of the 5 gates.
type ApprovalGateResult struct {
	Gate   string `json:"gate"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason"`
}

// PRApprovalState mirrors `public.pr_approval_state`.
type PRApprovalState struct {
	ID                 uuid.UUID            `json:"id"`
	WorkspaceID        uuid.UUID            `json:"workspaceId"`
	ReviewID           *uuid.UUID           `json:"reviewId,omitempty"`
	RepoNamespace      string               `json:"repoNamespace"`
	PullNumber         int                  `json:"pullNumber"`
	HeadSHA            string               `json:"headSha"`
	Action             ApprovalAction       `json:"action"`
	WithheldReason     string               `json:"withheldReason,omitempty"`
	Gates              []ApprovalGateResult `json:"gates"`
	EffectiveThreshold RiskLevel            `json:"effectiveThreshold"`
	SCMSubmitted       bool                 `json:"scmSubmitted"`
	SCMError           string               `json:"scmError,omitempty"`
	UpdatedAt          time.Time            `json:"updatedAt"`
}

// MergeRiskApprovalStore persists `pr_risk_assessments` and `pr_approval_state`.
type MergeRiskApprovalStore interface {
	SaveRiskAssessment(ctx context.Context, r MergeRiskAssessment) (*MergeRiskAssessment, error)
	SaveApprovalState(ctx context.Context, s PRApprovalState) (*PRApprovalState, error)
	GetLatestRiskAndApproval(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (*MergeRiskAssessment, *PRApprovalState, error)
}

// PostgresMergeRiskApprovalStore implements MergeRiskApprovalStore via `ExecWithTenant`.
type PostgresMergeRiskApprovalStore struct {
	client *database.Client
}

// NewPostgresMergeRiskApprovalStore constructs a Postgres-backed MergeRiskApprovalStore.
func NewPostgresMergeRiskApprovalStore(client *database.Client) *PostgresMergeRiskApprovalStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PostgresMergeRiskApprovalStore{client: client}
}

func (s *PostgresMergeRiskApprovalStore) SaveRiskAssessment(ctx context.Context, r MergeRiskAssessment) (*MergeRiskAssessment, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &r, nil
	}
	if r.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required for risk assessment")
	}
	fRaw, _ := json.Marshal(r.Factors)
	oRaw, _ := json.Marshal(r.MatchedOverrides)
	var saved MergeRiskAssessment
	err := s.client.ExecWithTenant(ctx, r.WorkspaceID, func(tx pgx.Tx) error {
		var outF, outO []byte
		var lvl, secLvl string
		err := tx.QueryRow(ctx, `
			INSERT INTO public.pr_risk_assessments (
				workspace_id, review_id, repo_namespace, pull_number, head_sha,
				risk_level, risk_score, security_risk, instructions_applied,
				factors_json, matched_overrides, file_list_truncated, fail_closed_reason, evaluated_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9,
				$10::jsonb, $11::jsonb, $12, $13, now()
			)
			ON CONFLICT (workspace_id, repo_namespace, pull_number, head_sha) DO UPDATE SET
				review_id = COALESCE(EXCLUDED.review_id, public.pr_risk_assessments.review_id),
				risk_level = EXCLUDED.risk_level,
				risk_score = EXCLUDED.risk_score,
				security_risk = EXCLUDED.security_risk,
				instructions_applied = EXCLUDED.instructions_applied,
				factors_json = EXCLUDED.factors_json,
				matched_overrides = EXCLUDED.matched_overrides,
				file_list_truncated = EXCLUDED.file_list_truncated,
				fail_closed_reason = EXCLUDED.fail_closed_reason,
				evaluated_at = now()
			RETURNING id, workspace_id, review_id, repo_namespace, pull_number, head_sha,
			          risk_level, risk_score, security_risk, instructions_applied,
			          factors_json, matched_overrides, file_list_truncated, fail_closed_reason, evaluated_at
		`, r.WorkspaceID, r.ReviewID, strings.TrimSpace(r.RepoNamespace), r.PullNumber, strings.TrimSpace(r.HeadSHA),
			string(r.RiskLevel), r.RiskScore, string(r.SecurityRisk), r.InstructionsApplied,
			string(fRaw), string(oRaw), r.FileListTruncated, r.FailClosedReason,
		).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.ReviewID, &saved.RepoNamespace, &saved.PullNumber, &saved.HeadSHA,
			&lvl, &saved.RiskScore, &secLvl, &saved.InstructionsApplied,
			&outF, &outO, &saved.FileListTruncated, &saved.FailClosedReason, &saved.EvaluatedAt,
		)
		if err != nil {
			return err
		}
		saved.RiskLevel = RiskLevel(lvl)
		saved.SecurityRisk = RiskLevel(secLvl)
		_ = json.Unmarshal(outF, &saved.Factors)
		_ = json.Unmarshal(outO, &saved.MatchedOverrides)
		saved.EffectiveThreshold = r.EffectiveThreshold
		saved.OverrideBlocksAuto = r.OverrideBlocksAuto
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

func (s *PostgresMergeRiskApprovalStore) SaveApprovalState(ctx context.Context, st PRApprovalState) (*PRApprovalState, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &st, nil
	}
	if st.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required for approval state")
	}
	gRaw, _ := json.Marshal(st.Gates)
	var saved PRApprovalState
	err := s.client.ExecWithTenant(ctx, st.WorkspaceID, func(tx pgx.Tx) error {
		var outG []byte
		var actStr, threshStr string
		err := tx.QueryRow(ctx, `
			INSERT INTO public.pr_approval_state (
				workspace_id, review_id, repo_namespace, pull_number, head_sha,
				action, withheld_reason, gates_json, effective_threshold, scm_submitted, scm_error, updated_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8::jsonb, $9, $10, $11, now()
			)
			ON CONFLICT (workspace_id, repo_namespace, pull_number, head_sha) DO UPDATE SET
				review_id = COALESCE(EXCLUDED.review_id, public.pr_approval_state.review_id),
				action = EXCLUDED.action,
				withheld_reason = EXCLUDED.withheld_reason,
				gates_json = EXCLUDED.gates_json,
				effective_threshold = EXCLUDED.effective_threshold,
				scm_submitted = EXCLUDED.scm_submitted,
				scm_error = EXCLUDED.scm_error,
				updated_at = now()
			RETURNING id, workspace_id, review_id, repo_namespace, pull_number, head_sha,
			          action, withheld_reason, gates_json, effective_threshold, scm_submitted, scm_error, updated_at
		`, st.WorkspaceID, st.ReviewID, strings.TrimSpace(st.RepoNamespace), st.PullNumber, strings.TrimSpace(st.HeadSHA),
			string(st.Action), st.WithheldReason, string(gRaw), string(st.EffectiveThreshold), st.SCMSubmitted, st.SCMError,
		).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.ReviewID, &saved.RepoNamespace, &saved.PullNumber, &saved.HeadSHA,
			&actStr, &saved.WithheldReason, &outG, &threshStr, &saved.SCMSubmitted, &saved.SCMError, &saved.UpdatedAt,
		)
		if err != nil {
			return err
		}
		saved.Action = ApprovalAction(actStr)
		saved.EffectiveThreshold = RiskLevel(threshStr)
		_ = json.Unmarshal(outG, &saved.Gates)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

func (s *PostgresMergeRiskApprovalStore) GetLatestRiskAndApproval(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (*MergeRiskAssessment, *PRApprovalState, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return nil, nil, nil
	}
	var riskOut *MergeRiskAssessment
	var appOut *PRApprovalState
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var r MergeRiskAssessment
		var fRaw, oRaw []byte
		var lvl, secLvl string
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, review_id, repo_namespace, pull_number, head_sha,
			       risk_level, risk_score, security_risk, instructions_applied,
			       factors_json, matched_overrides, file_list_truncated, fail_closed_reason, evaluated_at
			FROM public.pr_risk_assessments
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3
			ORDER BY evaluated_at DESC LIMIT 1
		`, wsID, strings.TrimSpace(repoNS), prNumber).Scan(
			&r.ID, &r.WorkspaceID, &r.ReviewID, &r.RepoNamespace, &r.PullNumber, &r.HeadSHA,
			&lvl, &r.RiskScore, &secLvl, &r.InstructionsApplied,
			&fRaw, &oRaw, &r.FileListTruncated, &r.FailClosedReason, &r.EvaluatedAt,
		)
		if err == nil {
			r.RiskLevel = RiskLevel(lvl)
			r.SecurityRisk = RiskLevel(secLvl)
			_ = json.Unmarshal(fRaw, &r.Factors)
			_ = json.Unmarshal(oRaw, &r.MatchedOverrides)
			riskOut = &r
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		var a PRApprovalState
		var gRaw []byte
		var actStr, threshStr string
		err2 := tx.QueryRow(ctx, `
			SELECT id, workspace_id, review_id, repo_namespace, pull_number, head_sha,
			       action, withheld_reason, gates_json, effective_threshold, scm_submitted, scm_error, updated_at
			FROM public.pr_approval_state
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3
			ORDER BY updated_at DESC LIMIT 1
		`, wsID, strings.TrimSpace(repoNS), prNumber).Scan(
			&a.ID, &a.WorkspaceID, &a.ReviewID, &a.RepoNamespace, &a.PullNumber, &a.HeadSHA,
			&actStr, &a.WithheldReason, &gRaw, &threshStr, &a.SCMSubmitted, &a.SCMError, &a.UpdatedAt,
		)
		if err2 == nil {
			a.Action = ApprovalAction(actStr)
			a.EffectiveThreshold = RiskLevel(threshStr)
			_ = json.Unmarshal(gRaw, &a.Gates)
			appOut = &a
		} else if !errors.Is(err2, pgx.ErrNoRows) {
			return err2
		}
		return nil
	})
	return riskOut, appOut, err
}

// MergeRiskJudgeFunc optionally adjusts whole-PR risk using custom `merge_risk_instructions`.
type MergeRiskJudgeFunc func(ctx context.Context, instructions string, in MergeRiskInput, baseline RiskLevel) (RiskLevel, string, error)

// EvaluateMergeRisk executes Reconcile-stage whole-PR merge risk scoring and applies the strictest-match
// team + path `overrides` resolver, failing closed whenever file lists are truncated.
func EvaluateMergeRisk(
	ctx context.Context,
	in MergeRiskInput,
	policy MergeRiskPolicyConfig,
	judge MergeRiskJudgeFunc,
	store MergeRiskApprovalStore,
) (*MergeRiskAssessment, error) {
	now := time.Now().UTC()
	effThresh := policy.MaxAutoApproveRisk
	if effThresh == "" {
		effThresh = RiskLow
	}

	out := &MergeRiskAssessment{
		WorkspaceID:         in.WorkspaceID,
		RepoNamespace:       strings.TrimSpace(in.RepoNamespace),
		PullNumber:          in.PullNumber,
		HeadSHA:             strings.TrimSpace(in.HeadSHA),
		RiskLevel:           RiskLow,
		SecurityRisk:        RiskLow,
		InstructionsApplied: strings.TrimSpace(policy.Instructions),
		Factors:             []MergeRiskFactor{},
		MatchedOverrides:    []string{},
		EffectiveThreshold:  effThresh,
		FileListTruncated:   in.FileListTruncated,
		EvaluatedAt:         now,
	}
	if in.ReviewID != uuid.Nil {
		rid := in.ReviewID
		out.ReviewID = &rid
	}

	files := collectChangedFilePaths(in)
	score := 0
	var critCount, highCount, medCount, secCount, skippedHeuristic int
	for _, f := range in.Findings {
		if in.AISynthesisFailed && noisefunnel.IsUnverifiedHeuristicFinding(f) {
			skippedHeuristic++
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(string(f.Severity))) {
		case "CRITICAL":
			critCount++
			score += 40
		case "HIGH":
			highCount++
			score += 22
		case "MEDIUM":
			medCount++
			score += 8
		}
		cat := strings.ToLower(string(f.Category))
		if strings.Contains(cat, "sec") || strings.Contains(cat, "auth") || strings.Contains(cat, "inj") {
			secCount++
		}
	}
	if skippedHeuristic > 0 {
		out.Factors = append(out.Factors, MergeRiskFactor{
			Name:   "unverified_heuristic_findings_excluded",
			Impact: "info",
			Detail: fmt.Sprintf("%d unverified heuristic static hint(s) excluded from risk scoring during AI synthesis failure", skippedHeuristic),
		})
	}
	if critCount > 0 {
		out.Factors = append(out.Factors, MergeRiskFactor{Name: "critical_findings", Impact: "critical", Detail: fmt.Sprintf("%d critical finding(s)", critCount)})
	}
	if highCount > 0 {
		out.Factors = append(out.Factors, MergeRiskFactor{Name: "high_findings", Impact: "high", Detail: fmt.Sprintf("%d high finding(s)", highCount)})
	}
	if secCount > 0 {
		out.SecurityRisk = RiskHigh
		if critCount > 0 {
			out.SecurityRisk = RiskCritical
		}
		out.Factors = append(out.Factors, MergeRiskFactor{Name: "security_findings", Impact: string(out.SecurityRisk), Detail: fmt.Sprintf("%d security-category finding(s)", secCount)})
	}
	if in.ExternalSecurityRisk != "" && in.ExternalSecurityRisk != RiskLevel("skipped") {
		if riskRank(in.ExternalSecurityRisk) > riskRank(out.SecurityRisk) {
			out.SecurityRisk = in.ExternalSecurityRisk
		}
		switch out.SecurityRisk {
		case RiskCritical:
			score += 35
		case RiskHigh:
			score += 20
		case RiskMedium:
			score += 8
		}
		out.Factors = append(out.Factors, MergeRiskFactor{
			Name:   "security_architecture_triad",
			Impact: string(out.SecurityRisk),
			Detail: fmt.Sprintf("PR security architecture triad max_security_risk=%s", out.SecurityRisk),
		})
	}
	if secInst := firstNonEmptyStr(in.SecurityRiskInstructions, policy.SecurityRiskInstructions); secInst != "" {
		if out.InstructionsApplied != "" {
			out.InstructionsApplied += "\n"
		}
		out.InstructionsApplied += "security_risk_instructions: " + secInst
	}

	if sensitiveHits := countSensitivePaths(files); sensitiveHits > 0 {
		score += sensitiveHits * 10
		out.Factors = append(out.Factors, MergeRiskFactor{Name: "sensitive_paths", Impact: "medium", Detail: fmt.Sprintf("%d sensitive auth/billing/migration path(s)", sensitiveHits)})
	}
	if len(files) >= 25 {
		score += 15
		out.Factors = append(out.Factors, MergeRiskFactor{Name: "large_change_surface", Impact: "medium", Detail: fmt.Sprintf("%d changed files", len(files))})
	}
	if in.BlastRadiusScore != nil && *in.BlastRadiusScore > 0 {
		score += int(math.Round((*in.BlastRadiusScore) * 20))
	}
	if in.SandboxTestsPassed != nil && !*in.SandboxTestsPassed {
		score += 30
		out.Factors = append(out.Factors, MergeRiskFactor{Name: "sandbox_tests_failed", Impact: "high", Detail: "sandbox verification tests failed"})
	}
	for _, cc := range in.CustomCheckResults {
		if !cc.Ignored && cc.Status == gates.CustomCheckError {
			score += 25
			out.Factors = append(out.Factors, MergeRiskFactor{Name: "custom_check_error", Impact: "high", Detail: cc.CheckRunName + ": " + cc.Reason})
		}
	}

	if score > 100 {
		score = 100
	}
	out.RiskScore = &score
	out.RiskLevel = riskFromScore(score, critCount, highCount)

	// Custom merge_risk_instructions optional AI reconciliation (strictly monotone or auditable)
	if judge != nil && strings.TrimSpace(policy.Instructions) != "" {
		if judgedLvl, note, err := judge(ctx, policy.Instructions, in, out.RiskLevel); err == nil && judgedLvl != "" {
			if riskRank(judgedLvl) > riskRank(out.RiskLevel) {
				out.RiskLevel = judgedLvl
			}
			out.Factors = append(out.Factors, MergeRiskFactor{Name: "merge_risk_instructions", Impact: string(judgedLvl), Detail: note})
		} else if err != nil {
			out.Factors = append(out.Factors, MergeRiskFactor{Name: "merge_risk_instructions", Impact: "unavailable", Detail: "instruction judge failed: " + err.Error()})
		}
	}

	// Team + Path Strictest-Match Overrides Resolver
	if in.FileListTruncated && len(policy.Overrides) > 0 {
		// Fail closed: never allow auto-approve or understated risk when changed files were truncated.
		out.RiskLevel = RiskCritical
		out.OverrideBlocksAuto = true
		out.FailClosedReason = "changed_file_list_truncated_override_safety"
		out.MatchedOverrides = append(out.MatchedOverrides, "FAIL_CLOSED_TRUNCATED_FILES")
		out.Factors = append(out.Factors, MergeRiskFactor{
			Name:   "override_fail_closed",
			Impact: "critical",
			Detail: "changed file list truncated while path/team overrides exist; failing closed",
		})
	} else {
		for _, ov := range policy.Overrides {
			if !matchesOverrideTeam(ov.Team, in.AuthorTeams) {
				continue
			}
			if len(ov.Paths) > 0 && !matchesOverridePaths(files, ov.Paths) {
				continue
			}
			ruleLabel := strings.TrimSpace(ov.Name)
			if ruleLabel == "" {
				ruleLabel = fmt.Sprintf("team=%s paths=%v", ov.Team, ov.Paths)
			}
			out.MatchedOverrides = append(out.MatchedOverrides, ruleLabel)
			if ov.MinimumRisk != "" && riskRank(ov.MinimumRisk) > riskRank(out.RiskLevel) {
				out.RiskLevel = ov.MinimumRisk
			}
			if ov.MaxAllowedRisk != "" && riskRank(ov.MaxAllowedRisk) < riskRank(out.EffectiveThreshold) {
				out.EffectiveThreshold = ov.MaxAllowedRisk
			}
			if ov.BlockAutoApprove {
				out.OverrideBlocksAuto = true
			}
		}
	}

	if store != nil && in.WorkspaceID != uuid.Nil {
		saved, err := store.SaveRiskAssessment(ctx, *out)
		if err != nil {
			return out, err
		}
		return saved, nil
	}
	return out, nil
}

// EvaluateAutoApproval5Gates executes the strict 5-gate automatic approval state machine and
// optionally persists to `pr_approval_state`.
func EvaluateAutoApproval5Gates(
	ctx context.Context,
	in MergeRiskInput,
	policy MergeRiskPolicyConfig,
	risk *MergeRiskAssessment,
	store MergeRiskApprovalStore,
) (*PRApprovalState, error) {
	if risk == nil {
		return nil, errors.New("merge risk assessment is required before evaluating approval gates")
	}
	st := &PRApprovalState{
		WorkspaceID:        in.WorkspaceID,
		RepoNamespace:      strings.TrimSpace(in.RepoNamespace),
		PullNumber:         in.PullNumber,
		HeadSHA:            strings.TrimSpace(in.HeadSHA),
		EffectiveThreshold: risk.EffectiveThreshold,
		UpdatedAt:          time.Now().UTC(),
	}
	if in.ReviewID != uuid.Nil {
		rid := in.ReviewID
		st.ReviewID = &rid
	}

	hasCriticalOrHigh := false
	for _, f := range in.Findings {
		if in.AISynthesisFailed && noisefunnel.IsUnverifiedHeuristicFinding(f) {
			continue
		}
		sev := strings.ToUpper(strings.TrimSpace(string(f.Severity)))
		if sev == "CRITICAL" || sev == "HIGH" {
			hasCriticalOrHigh = true
			break
		}
	}
	hasFailedEnforcedCheck := false
	for _, cc := range in.CustomCheckResults {
		if !cc.Ignored && cc.Mode == gates.ModeEnforce && (cc.Status == gates.CustomCheckError || cc.Status == gates.CustomCheckInconclusive) {
			hasFailedEnforcedCheck = true
			break
		}
	}

	// Evaluate the 5 mandatory gates in fixed audit order.
	effectiveAutoApprove := !autoApproveCleanPRsKillSwitch && policy.AutoApproveEnabled
	g1 := ApprovalGateResult{
		Gate:   "1_policy_enabled",
		Passed: effectiveAutoApprove && !in.IsDraft && !in.DryRun,
		Reason: "auto-approval policy enabled for non-draft live PR",
	}
	if autoApproveCleanPRsKillSwitch && policy.AutoApproveEnabled {
		g1.Reason = "auto_approve_clean_prs is hard-disabled by security kill switch (P0-00)"
	} else if !policy.AutoApproveEnabled {
		g1.Reason = "auto_approve_clean_prs disabled by repository/organization policy"
	} else if in.IsDraft {
		g1.Reason = "pull request is in draft state"
	} else if in.DryRun {
		g1.Reason = "dry-run review mode never submits SCM approvals"
	}

	g2 := ApprovalGateResult{
		Gate:   "2_coverage_complete",
		Passed: !in.AISynthesisFailed && !in.LowCoverage && !risk.FileListTruncated,
		Reason: "semantic analysis completed without diff truncation or low coverage",
	}
	if in.AISynthesisFailed {
		g2.Reason = "AI synthesis failed during review run"
	} else if in.LowCoverage {
		g2.Reason = "diff coverage incomplete"
	} else if risk.FileListTruncated {
		g2.Reason = firstNonEmptyStr(risk.FailClosedReason, "changed file list truncated")
	}

	sandboxTestsConfirmed := !in.SandboxUnavailable && in.SandboxTestsPassed != nil && *in.SandboxTestsPassed
	g3 := ApprovalGateResult{
		Gate:   "3_blocking_findings_clear",
		Passed: !hasCriticalOrHigh && !hasFailedEnforcedCheck && sandboxTestsConfirmed,
		Reason: "zero CRITICAL/HIGH findings, enforced pre-merge checks, or sandbox failures",
	}
	if hasCriticalOrHigh {
		g3.Reason = "blocking CRITICAL or HIGH finding(s) remain active"
	} else if hasFailedEnforcedCheck {
		g3.Reason = "one or more enforced custom pre-merge checks failed or remained inconclusive"
	} else if in.SandboxUnavailable {
		g3.Reason = "sandbox verification was unavailable; unverified reviews cannot auto-approve"
	} else if in.SandboxTestsPassed == nil {
		g3.Reason = "sandbox verification tests did not execute (unverified); fail-closed gate blocks approval"
	} else if !*in.SandboxTestsPassed {
		g3.Reason = "sandbox verification tests failed"
	}

	g4 := ApprovalGateResult{
		Gate:   "4_merge_risk_within_threshold",
		Passed: !risk.OverrideBlocksAuto && riskRank(risk.RiskLevel) <= riskRank(risk.EffectiveThreshold),
		Reason: fmt.Sprintf("merge risk %q <= threshold %q", risk.RiskLevel, risk.EffectiveThreshold),
	}
	if risk.OverrideBlocksAuto {
		g4.Reason = fmt.Sprintf("matched strictest override (%s) blocks auto-approval", strings.Join(risk.MatchedOverrides, ", "))
	} else if riskRank(risk.RiskLevel) > riskRank(risk.EffectiveThreshold) {
		g4.Reason = fmt.Sprintf("merge risk %q exceeds effective threshold %q", risk.RiskLevel, risk.EffectiveThreshold)
	}

	g5 := ApprovalGateResult{
		Gate:   "5_head_commit_current",
		Passed: strings.TrimSpace(in.HeadSHA) != "" && !in.Superseded,
		Reason: "head SHA verified current and not superseded by newer commit",
	}
	if strings.TrimSpace(in.HeadSHA) == "" {
		g5.Reason = "missing head commit SHA"
	} else if in.Superseded {
		g5.Reason = "review superseded by newer commit on pull request"
	}

	st.Gates = []ApprovalGateResult{g1, g2, g3, g4, g5}

	// Resolve deterministic state machine transition:
	// REQUEST_CHANGES > APPROVE / DISMISS > WITHHELD > COMMENT
	if hasCriticalOrHigh || hasFailedEnforcedCheck {
		st.Action = ActionRequestChanges
		st.WithheldReason = g3.Reason
	} else if in.AISynthesisFailed {
		st.Action = ActionComment
		st.WithheldReason = g2.Reason
	} else if g1.Passed && g2.Passed && g3.Passed && g4.Passed && g5.Passed {
		if in.PriorBlockingRevID > 0 {
			st.Action = ActionDismiss
		} else {
			st.Action = ActionApprove
		}
	} else if !policy.AutoApproveEnabled {
		st.Action = ActionComment
		st.WithheldReason = g1.Reason
	} else {
		st.Action = ActionWithheld
		var failing []string
		for _, g := range st.Gates {
			if !g.Passed {
				failing = append(failing, g.Gate+": "+g.Reason)
			}
		}
		st.WithheldReason = "Automatic approval withheld (" + strings.Join(failing, "; ") + ")"
	}

	if store != nil && in.WorkspaceID != uuid.Nil {
		saved, err := store.SaveApprovalState(ctx, *st)
		if err != nil {
			return st, err
		}
		return saved, nil
	}
	return st, nil
}

// RenderRiskAndApprovalBadge renders a compact summary block for the PR walkthrough card.
func RenderRiskAndApprovalBadge(r *MergeRiskAssessment, a *PRApprovalState) string {
	if r == nil && a == nil {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<details open>\n<summary>⚖️ Merge Risk & Approval Decision Gate</summary>\n\n")
	if r != nil {
		scoreStr := "unavailable"
		if r.RiskScore != nil {
			scoreStr = fmt.Sprintf("%d/100", *r.RiskScore)
		}
		sb.WriteString(fmt.Sprintf("- **Merge Risk:** `%s` (Score: `%s` · Security: `%s` · Threshold: `%s`)\n",
			r.RiskLevel, scoreStr, r.SecurityRisk, r.EffectiveThreshold))
		if len(r.MatchedOverrides) > 0 {
			sb.WriteString(fmt.Sprintf("- **Team/Path Overrides:** `%s`\n", strings.Join(r.MatchedOverrides, "`, `")))
		}
		if r.FailClosedReason != "" {
			sb.WriteString(fmt.Sprintf("- **Fail-Closed Guard:** `%s`\n", r.FailClosedReason))
		}
	}
	if a != nil {
		sb.WriteString(fmt.Sprintf("- **Approval State:** `%s`", a.Action))
		if a.WithheldReason != "" {
			sb.WriteString(" — " + SanitizeMarkdownComment(a.WithheldReason))
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\n</details>\n")
	return sb.String()
}

func riskFromScore(score, critCount, highCount int) RiskLevel {
	if critCount > 0 || score >= 75 {
		return RiskCritical
	}
	if highCount > 0 || score >= 45 {
		return RiskHigh
	}
	if score >= 20 {
		return RiskMedium
	}
	return RiskLow
}

func collectChangedFilePaths(in MergeRiskInput) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		p = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(p), "./"), "/")
		if p == "" || p == "/dev/null" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, f := range in.ChangedFiles {
		add(f)
	}
	for _, p := range in.Patches {
		add(p.NewPath)
		add(p.OldPath)
	}
	return out
}

func countSensitivePaths(files []string) int {
	hits := 0
	for _, f := range files {
		low := strings.ToLower(f)
		if strings.Contains(low, "auth") || strings.Contains(low, "billing") ||
			strings.Contains(low, "payment") || strings.Contains(low, "migration") ||
			strings.Contains(low, "rbac") || strings.Contains(low, "crypto") ||
			strings.Contains(low, "kms") || strings.Contains(low, "security") {
			hits++
		}
	}
	return hits
}

func matchesOverrideTeam(ruleTeam string, authorTeams []string) bool {
	rt := strings.ToLower(strings.TrimSpace(ruleTeam))
	if rt == "" || rt == "*" {
		return true
	}
	for _, t := range authorTeams {
		if strings.ToLower(strings.TrimSpace(t)) == rt {
			return true
		}
	}
	return false
}

func matchesOverridePaths(files, globs []string) bool {
	for _, f := range files {
		for _, g := range globs {
			if utils.MatchDoublestarGlob(strings.TrimSpace(g), f) {
				return true
			}
		}
	}
	return false
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
