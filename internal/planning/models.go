package planning

import (
	"time"

	"github.com/google/uuid"
)

// PlanStatus models the lifecycle state of a Coding Plan.
type PlanStatus string

const (
	StatusResolvingRepo PlanStatus = "resolving_repo"
	StatusGenerating    PlanStatus = "generating"
	StatusNeedsReview   PlanStatus = "needs_review"
	StatusApproved      PlanStatus = "approved"
	StatusFailed        PlanStatus = "failed"
)

// AttachmentSpec describes a user-uploaded PRD/PDF/image/text attachment.
type AttachmentSpec struct {
	ID            string `json:"id"`
	Filename      string `json:"filename"`
	MimeType      string `json:"mimeType"`
	SizeBytes     int    `json:"sizeBytes"`
	ContentBase64 string `json:"contentBase64,omitempty"`
	ExtractedText string `json:"extractedText,omitempty"`
	PageCount     int    `json:"pageCount,omitempty"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`
	ParserKind    string `json:"parserKind,omitempty"` // sandbox | deterministic_pdf | image_vision | text
}

// RepoCandidate represents a workspace repository considered by the 3-step Repo Resolver.
type RepoCandidate struct {
	RepositoryID  uuid.UUID `json:"repositoryId"`
	NamespacePath string    `json:"namespacePath"`
	Provider      string    `json:"provider"`
	DefaultBranch string    `json:"defaultBranch"`
	Description   string    `json:"description,omitempty"`
	Score         float64   `json:"score"`
	MatchReason   string    `json:"matchReason,omitempty"`
}

// RepoResolutionResult records which tier of the 3-step resolver resolved (or paused) the plan.
type RepoResolutionResult struct {
	Resolved             bool            `json:"resolved"`
	Tier                 string          `json:"tier"` // explicit_url | explicit_directive | vector_prediction | needs_disambiguation | failed
	RepositoryID         *uuid.UUID      `json:"repositoryId,omitempty"`
	NamespacePath        string          `json:"namespacePath,omitempty"`
	Confidence           float64         `json:"confidence"`
	Candidates           []RepoCandidate `json:"candidates"`
	DisambiguationPrompt string          `json:"disambiguationPrompt,omitempty"`
}

// PlanResearch summarizes Code Graph, Knowledge Base, and Related Issues evidence.
type PlanResearch struct {
	ReferencedFiles []string `json:"referencedFiles"`
	ExistingSymbols []string `json:"existingSymbols"`
	Patterns        []string `json:"patterns"`
	Dependencies    []string `json:"dependencies"`
	RelatedIssues   []string `json:"relatedIssues"`
	KBSources       []string `json:"kbSources"`
}

// DesignChoice captures one architectural decision with explicit rationale and trade-offs.
type DesignChoice struct {
	Decision     string   `json:"decision"`
	Rationale    string   `json:"rationale"`
	Alternatives []string `json:"alternatives"`
	TradeOffs    string   `json:"tradeOffs,omitempty"`
}

// PlanTask represents a granular file-level work item inside a Phase.
type PlanTask struct {
	TaskID      string   `json:"taskId"`
	PhaseID     string   `json:"phaseId"`
	Title       string   `json:"title"`
	FilePaths   []string `json:"filePaths"`
	Details     string   `json:"details"`
	VerifySteps string   `json:"verifySteps,omitempty"`
}

// PlanPhase groups ordered milestones with a dedicated phase-level Agent Prompt.
type PlanPhase struct {
	PhaseID          string     `json:"phaseId"`
	Order            int        `json:"order"`
	Title            string     `json:"title"`
	Goal             string     `json:"goal"`
	Tasks            []PlanTask `json:"tasks"`
	PhaseAgentPrompt string     `json:"phaseAgentPrompt"`
}

// SanitizerWarning records a potentially hazardous Trojan command or injection pattern stripped from prompts.
type SanitizerWarning struct {
	RuleID  string `json:"ruleId"`
	Pattern string `json:"pattern"`
	Context string `json:"context"`
	Action  string `json:"action"` // neutralized | stripped | flagged
}

// CodingPlanVersion represents an immutable v1/v2/v3 synthesis of a Coding Plan.
type CodingPlanVersion struct {
	ID                  uuid.UUID          `json:"id"`
	WorkspaceID         uuid.UUID          `json:"workspaceId"`
	PlanID              uuid.UUID          `json:"planId"`
	VersionNum          int                `json:"versionNum"`
	BaseCommitSHA       string             `json:"baseCommitSha"`
	SummaryMD           string             `json:"summaryMd"`
	Research            PlanResearch       `json:"research"`
	DesignChoices       []DesignChoice     `json:"designChoices"`
	Phases              []PlanPhase        `json:"phases"`
	Tasks               []PlanTask         `json:"tasks"`
	CombinedAgentPrompt string             `json:"combinedAgentPrompt"`
	SanitizerWarnings   []SanitizerWarning `json:"sanitizerWarnings"`
	ContextSources      []string           `json:"contextSources"`
	TriggerReason       string             `json:"triggerReason"` // initial | chat_refinement | redo_replan
	CreatedByUserID     *uuid.UUID         `json:"createdByUserId,omitempty"`
	CreatedAt           time.Time          `json:"createdAt"`
}

// CodingPlan is the mutable header pointing to an immutable active version.
type CodingPlan struct {
	ID               uuid.UUID            `json:"id"`
	WorkspaceID      uuid.UUID            `json:"workspaceId"`
	RepositoryID     *uuid.UUID           `json:"repositoryId,omitempty"`
	SourceKind       string               `json:"sourceKind"`
	IndexedIssueID   *uuid.UUID           `json:"indexedIssueId,omitempty"`
	SourcePullNumber int                  `json:"sourcePullNumber,omitempty"`
	Title            string               `json:"title"`
	InputPrompt      string               `json:"inputPrompt"`
	Attachments      []AttachmentSpec     `json:"attachments"`
	RepoResolution   RepoResolutionResult `json:"repoResolution"`
	Status           PlanStatus           `json:"status"`
	ActiveVersionID  *uuid.UUID           `json:"activeVersionId,omitempty"`
	IssueCommentID   string               `json:"issueCommentId,omitempty"`
	CreatedByUserID  *uuid.UUID           `json:"createdByUserId,omitempty"`
	CreatedAt        time.Time            `json:"createdAt"`
	UpdatedAt        time.Time            `json:"updatedAt"`
}

// CodingPlanMessage records version-locked collaborative refinement chat.
type CodingPlanMessage struct {
	ID                 uuid.UUID  `json:"id"`
	WorkspaceID        uuid.UUID  `json:"workspaceId"`
	PlanID             uuid.UUID  `json:"planId"`
	PlanVersionID      uuid.UUID  `json:"planVersionId"`
	Role               string     `json:"role"` // user | assistant
	AuthorUserID       *uuid.UUID `json:"authorUserId,omitempty"`
	ExternalCommentID  string     `json:"externalCommentId,omitempty"`
	BodyMD             string     `json:"bodyMd"`
	AppliedInVersionID *uuid.UUID `json:"appliedInVersionId,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
}

// CodingPlanHandoff logs phase-selectable external or Coding Agent handoffs.
type CodingPlanHandoff struct {
	ID                   uuid.UUID  `json:"id"`
	WorkspaceID          uuid.UUID  `json:"workspaceId"`
	PlanVersionID        uuid.UUID  `json:"planVersionId"`
	SelectedPhaseIDs     []string   `json:"selectedPhaseIds"`
	HandoffKind          string     `json:"handoffKind"` // prompt_copy | mcp_fetch | coding_agent_task
	CodingAgentSessionID *uuid.UUID `json:"codingAgentSessionId,omitempty"`
	ActorUserID          uuid.UUID  `json:"actorUserId"`
	CompiledPrompt       string     `json:"compiledPrompt,omitempty"`
	CreatedAt            time.Time  `json:"createdAt"`
}

// AutoPlanningRuleset configures label/tracker-driven auto-planning (!exclude beats include).
type AutoPlanningRuleset struct {
	ID            uuid.UUID      `json:"id"`
	WorkspaceID   uuid.UUID      `json:"workspaceId"`
	RepositoryID  *uuid.UUID     `json:"repositoryId,omitempty"`
	Provider      string         `json:"provider"`
	Enabled       bool           `json:"enabled"`
	IncludeLabels []string       `json:"includeLabels"`
	ExcludeLabels []string       `json:"excludeLabels"`
	AllowBotLabels bool          `json:"allowBotLabels"`
	TrackerFilter map[string]any `json:"trackerFilter"`
	UpdatedBy     uuid.UUID      `json:"updatedBy"`
	UpdatedAt     time.Time      `json:"updatedAt"`
}

// PlanDriftReport indicates whether the repository HEAD drifted from the plan's base_commit_sha.
type PlanDriftReport struct {
	Drifted           bool     `json:"drifted"`
	BaseCommitSHA     string   `json:"baseCommitSha"`
	LiveHeadSHA       string   `json:"liveHeadSha"`
	ChangedFilesCount int      `json:"changedFilesCount"`
	ChangedFiles      []string `json:"changedFiles"`
	Message           string   `json:"message,omitempty"`
}
