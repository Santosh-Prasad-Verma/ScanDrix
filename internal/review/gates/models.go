package gates

import (
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// GateMode controls how gate failures map to SCM check conclusions.
type GateMode string

const (
	ModeDryRun  GateMode = "dry-run"
	ModeWarn    GateMode = "warn"
	ModeEnforce GateMode = "enforce"
)

// GateStatus represents the deterministic evaluation outcome for a single gate.
type GateStatus string

const (
	StatusPass    GateStatus = "pass"
	StatusWarn    GateStatus = "warn"
	StatusFail    GateStatus = "fail"
	StatusSkipped GateStatus = "skipped"
)

// GatePolicyConfig configures pre-merge check gates. Effective policies must originate
// from workspace settings or the protected base branch; unmerged PR overrides may only tighten checks.
type GatePolicyConfig struct {
	Enabled                 bool     `json:"enabled"`
	Mode                    GateMode `json:"mode"`
	FromProtectedBranch     bool     `json:"fromProtectedBranch"`
	MaxCritical             *int     `json:"maxCritical,omitempty"`
	MaxHigh                 *int     `json:"maxHigh,omitempty"`
	BlockUnresolvedThreads  bool     `json:"blockUnresolvedThreads"`
	MaxBlastRadiusScore     *float64 `json:"maxBlastRadiusScore,omitempty"`
	RequireLinkedTicket     bool     `json:"requireLinkedTicket"`
	RequireSandboxTestsPass bool     `json:"requireSandboxTestsPass"`
}

// DefaultGatePolicyConfig returns safe production defaults (enabled in warn mode, 0 criticals).
func DefaultGatePolicyConfig() GatePolicyConfig {
	zeroCrit := 0
	return GatePolicyConfig{
		Enabled:             true,
		Mode:                ModeWarn,
		FromProtectedBranch: true,
		MaxCritical:         &zeroCrit,
	}
}

// GateInput carries measured PR facts evaluated by the pre-merge gate engine.
// Absent metrics use nil pointers so skipped/unmeasured states remain explicit.
type GateInput struct {
	WorkspaceID             uuid.UUID            `json:"workspaceId"`
	RepositoryID            string               `json:"repositoryId"`
	RepoNamespace           string               `json:"repoNamespace"`
	Provider                models.SCMProvider   `json:"provider"`
	PullNumber              int                  `json:"pullNumber"`
	HeadSHA                 string               `json:"headSha"`
	Findings                []models.CodeFinding `json:"findings"`
	UnresolvedThreadsCount  *int                 `json:"unresolvedThreadsCount,omitempty"`
	BlastRadiusImpactScore  *float64             `json:"blastRadiusImpactScore,omitempty"`
	LinkedTicketKeys        []string             `json:"linkedTicketKeys,omitempty"`
	SandboxTestsExecuted    bool                 `json:"sandboxTestsExecuted"`
	SandboxTestsPassed      *bool                `json:"sandboxTestsPassed,omitempty"`
}

// GateCheckResult records the deterministic outcome for one named pre-merge check.
type GateCheckResult struct {
	ID          uuid.UUID      `json:"id"`
	WorkspaceID uuid.UUID      `json:"workspaceId"`
	RepoID      string         `json:"repositoryId"`
	PullNumber  int            `json:"pullNumber"`
	HeadSHA     string         `json:"headSha"`
	GateName    string         `json:"gateName"`
	Mode        GateMode       `json:"mode"`
	Status      GateStatus     `json:"status"`
	Reason      string         `json:"reason"`
	Metrics     map[string]any `json:"metrics,omitempty"`
	EvaluatedAt time.Time      `json:"evaluatedAt"`
}

// GateEvaluationSummary aggregates all gate checks and derived SCM check conclusion.
type GateEvaluationSummary struct {
	Mode              GateMode          `json:"mode"`
	OverallStatus     GateStatus        `json:"overallStatus"`
	CheckConclusion   string            `json:"checkConclusion"` // "success", "neutral", "failure"
	ShouldBlockMerge  bool              `json:"shouldBlockMerge"`
	Checks            []GateCheckResult `json:"checks"`
	Unavailable       []string          `json:"unavailable,omitempty"`
	SecurityWarnings  []string          `json:"securityWarnings,omitempty"`
	MarkdownSummary   string            `json:"markdownSummary"`
	EvaluatedAt       time.Time         `json:"evaluatedAt"`
}
