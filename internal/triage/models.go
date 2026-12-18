package triage

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// WorkflowBucket represents the deterministic next-action state of a pull request.
type WorkflowBucket string

const (
	BucketNotReviewed        WorkflowBucket = "not_reviewed"
	BucketDraft              WorkflowBucket = "draft"
	BucketChecksFailing      WorkflowBucket = "checks_failing"
	BucketChecksPending      WorkflowBucket = "checks_pending"
	BucketNeedsRebase        WorkflowBucket = "needs_rebase"
	BucketAuthorActionNeeded WorkflowBucket = "author_action_needed"
	BucketNeedsHumanReview   WorkflowBucket = "needs_human_review"
	BucketReadyToMerge       WorkflowBucket = "ready_to_merge"
	BucketDone               WorkflowBucket = "done"
)

// PriorityLevel represents triage urgency classes stored on triage_prs.
type PriorityLevel string

const (
	PriorityP0             PriorityLevel = "P0"
	PriorityP1             PriorityLevel = "P1"
	PriorityP2             PriorityLevel = "P2"
	PriorityP3             PriorityLevel = "P3"
	PriorityCloseCandidate PriorityLevel = "close_candidate"
	PriorityNone           PriorityLevel = "none"
)

// TriagePR is the materialized read-model row in public.triage_prs.
type TriagePR struct {
	ID                     uuid.UUID       `json:"id"`
	WorkspaceID            uuid.UUID       `json:"workspace_id"`
	RepositoryID           uuid.UUID       `json:"repository_id"`
	Provider               string          `json:"provider"`
	ExternalPRID           string          `json:"external_pr_id"`
	PRNumber               int             `json:"pr_number"`
	PRURL                  string          `json:"pr_url"`
	HeadSHA                string          `json:"head_sha"`
	BaseBranch             string          `json:"base_branch"`
	State                  string          `json:"state"` // open | closed | merged
	IsDraft                bool            `json:"is_draft"`
	IsTracked              bool            `json:"is_tracked"`
	AuthorGitID            string          `json:"author_git_id"`
	Title                  string          `json:"title"`
	Additions              int             `json:"additions"`
	Deletions              int             `json:"deletions"`
	MergeableState         *string         `json:"mergeable_state,omitempty"`
	CommitsBehindBase      int             `json:"commits_behind_base"`
	ProviderReviewDecision *string         `json:"provider_review_decision,omitempty"`
	CheckRollupState       *string         `json:"check_rollup_state,omitempty"`
	Reviewers              []string        `json:"reviewers"`
	Labels                 []string        `json:"labels"`
	ModifiedPaths          []string        `json:"modified_paths"`
	SignalsCommitSHA       *string         `json:"signals_commit_sha,omitempty"`
	ChangeType             *string         `json:"change_type,omitempty"`
	MaxIssueSeverity       *string         `json:"max_issue_severity,omitempty"`
	BlastRadius            *string         `json:"blast_radius,omitempty"`
	SecurityArchRisk       *string         `json:"security_arch_risk,omitempty"`
	MergeRisk              *string         `json:"merge_risk,omitempty"`
	ReviewDepth            *float64        `json:"review_depth,omitempty"`
	DownstreamBlockedCount int             `json:"downstream_blocked_count"`
	LinkedIssuePriority    *string         `json:"linked_issue_priority,omitempty"`
	WorkflowBucket         WorkflowBucket  `json:"workflow_bucket"`
	ComputedPriority       *string         `json:"computed_priority,omitempty"`
	ManualPriority         *string         `json:"manual_priority,omitempty"`
	ManualPriorityReason   *string         `json:"manual_priority_reason,omitempty"`
	ManualPriorityBy       *uuid.UUID      `json:"manual_priority_by,omitempty"`
	PriorityReason         *string         `json:"priority_reason,omitempty"`
	PriorityReasonSource   *string         `json:"priority_reason_source,omitempty"`
	CloseNominationSource  *string         `json:"close_nomination_source,omitempty"`
	CloseNominationDetail  json.RawMessage `json:"close_nomination_detail,omitempty"`
	CloseCommentPosted     bool            `json:"close_comment_posted"`
	CloseCommentText       *string         `json:"close_comment_text,omitempty"`
	LastHumanActivityAt    time.Time       `json:"last_human_activity_at"`
	CreatedAt              time.Time       `json:"created_at"`
	UpdatedAt              time.Time       `json:"updated_at"`

	// Ephemeral view fields populated per caller/projection.
	EffectivePriority string   `json:"effective_priority"`
	SignalsFresh      bool     `json:"signals_fresh"`
	ComplexityUnits   float64  `json:"complexity_units"`
	FocusLane         string   `json:"focus_lane,omitempty"` // now | next | later
	UserIgnoredClose  bool     `json:"user_ignored_close,omitempty"`
	Unavailable       []string `json:"unavailable,omitempty"`
}

// SavedView stores per-user List/Board queries up to the DB trigger cap of 50.
type SavedView struct {
	ID          uuid.UUID       `json:"id"`
	WorkspaceID uuid.UUID       `json:"workspace_id"`
	UserID      uuid.UUID       `json:"user_id"`
	Name        string          `json:"name"`
	FilterQuery json.RawMessage `json:"filter_query_json"`
	GroupBy     string          `json:"group_by"`
	SortSpec    json.RawMessage `json:"sort_spec_json"`
	Layout      string          `json:"layout"` // list | board
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// FocusViewResponse separates open PRs into Now and Next lanes bounded by user capacity.
type FocusViewResponse struct {
	Now              []TriagePR        `json:"now"`
	Next             []TriagePR        `json:"next"`
	Later            []TriagePR        `json:"later"`
	CapacityUnits    *float64          `json:"capacity_units"`
	UsedNowUnits     float64           `json:"used_now_units"`
	Unavailable      []UnavailableItem `json:"unavailable,omitempty"`
	TotalEvaluated   int               `json:"total_evaluated"`
}

// UnavailableItem provides machine-readable metric absence per AGENTS.md section 2.7.
type UnavailableItem struct {
	Metric string `json:"metric"`
	Reason string `json:"reason"` // no_data_source | no_defined_formula | insufficient_data
}

// PriorityRuleClause defines a compiled rule inside triage_priority_guidance.
type PriorityRuleClause struct {
	Field    string `json:"field"`
	Op       string `json:"op"`
	Value    string `json:"value"`
	Priority string `json:"priority"` // P0 | P1 | P2 | P3
	Reason   string `json:"reason"`
}

// PriorityGuidance holds versioned workspace triage priority guidance.
type PriorityGuidance struct {
	ID              uuid.UUID            `json:"id"`
	WorkspaceID     uuid.UUID            `json:"workspace_id"`
	RawInstructions string               `json:"raw_instructions"`
	CompiledRules   []PriorityRuleClause `json:"compiled_rules_json"`
	Version         int                  `json:"version"`
	UpdatedBy       uuid.UUID            `json:"updated_by"`
	UpdatedAt       time.Time            `json:"updated_at"`
}

// RuleCondition is an atomic predicate within an AND clause.
type RuleCondition struct {
	Field string `json:"field"`
	Op    string `json:"op"` // eq | neq | in | not_in | contains | matches_glob | gte | lte | gt | lt
	Value any    `json:"value"`
}

// TriggerGroup represents one AND-conjunction inside a DNF rule (evaluated as OR over groups).
type TriggerGroup struct {
	All []RuleCondition `json:"all"`
}

// GitActionConfig parameterizes automated SCM mutations for triage_automation_rules.
type GitActionConfig struct {
	Labels              []string `json:"labels,omitempty"`
	NoticePeriodHours   int      `json:"notice_period_hours,omitempty"`
	CloseComment        string   `json:"close_comment,omitempty"`
	RequireCleanChecks  bool     `json:"require_clean_checks,omitempty"`
	ShadowMode          bool     `json:"shadow_mode,omitempty"`
	AutoFixInstructions string   `json:"auto_fix_instructions,omitempty"`
}

// SlackActionConfig targets Slack digests/pings from a DNF rule.
type SlackActionConfig struct {
	ChannelID string `json:"channel_id,omitempty"`
	NotifyDM  bool   `json:"notify_dm,omitempty"`
	Message   string `json:"message,omitempty"`
}

// TriageRule mirrors public.triage_automation_rules with dual-authority metadata.
type TriageRule struct {
	ID                  uuid.UUID          `json:"id"`
	WorkspaceID         uuid.UUID          `json:"workspace_id"`
	Title               string             `json:"title"`
	Status              string             `json:"status"` // active | paused | draft_paused
	RepoScopeMode       string             `json:"repo_scope_mode"` // all | selected
	RepoFilters         []uuid.UUID        `json:"repo_filters_json"`
	TriggerGroups       []TriggerGroup     `json:"trigger_groups_json"`
	GitActionType       *string            `json:"git_action_type,omitempty"` // merge | close | auto_fix | add_label
	GitActionConfig     GitActionConfig    `json:"git_action_config_json"`
	SlackActionConfig   *SlackActionConfig `json:"slack_action_config_json,omitempty"`
	BoundaryActivatedAt *time.Time         `json:"boundary_activated_at,omitempty"`
	CreatedBy           uuid.UUID          `json:"created_by"`
	ApprovedByAdmin     *uuid.UUID         `json:"approved_by_admin,omitempty"`
	CreatedAt           time.Time          `json:"created_at"`
	UpdatedAt           time.Time          `json:"updated_at"`
}

// RulePreviewMatch summarizes one PR matched during dry-run preview (max 50 PRs).
type RulePreviewMatch struct {
	PRID       uuid.UUID `json:"pr_id"`
	PRNumber   int       `json:"pr_number"`
	Title      string    `json:"title"`
	Author     string    `json:"author"`
	Workflow   string    `json:"workflow_bucket"`
	WouldRun   string    `json:"would_run"`
	ShadowOnly bool      `json:"shadow_only"`
}

// RuleExecution mirrors public.triage_rule_executions.
type RuleExecution struct {
	ID                 uuid.UUID  `json:"id"`
	WorkspaceID        uuid.UUID  `json:"workspace_id"`
	RuleID             uuid.UUID  `json:"rule_id"`
	TriagePRID         uuid.UUID  `json:"triage_pr_id"`
	State              string     `json:"state"` // notice_waiting | queued | queued_in_provider | executed | cancelled | failed
	NoticeCommentID    *string    `json:"notice_comment_id,omitempty"`
	ScheduledExecuteAt *time.Time `json:"scheduled_execute_at,omitempty"`
	RuleVersionHash    string     `json:"rule_version_hash"`
	RecipientKey       string     `json:"recipient_key"`
	ErrorMessage       *string    `json:"error_message,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// SlackSubscription mirrors public.triage_slack_subscriptions.
type SlackSubscription struct {
	ID                    uuid.UUID   `json:"id"`
	WorkspaceID           uuid.UUID   `json:"workspace_id"`
	UserID                uuid.UUID   `json:"user_id"`
	Kind                  string      `json:"kind"` // daily_digest | pr_home_follow | pr_channel_follow
	TriagePRID            *uuid.UUID  `json:"triage_pr_id,omitempty"`
	Frequency             *string     `json:"frequency,omitempty"` // once_daily | twice_daily | off
	Timezone              *string     `json:"timezone,omitempty"`
	RepoIDs               []uuid.UUID `json:"repo_ids"`
	RoleFilter            *string     `json:"role_filter,omitempty"`
	TargetChannelID       *string     `json:"target_channel_id,omitempty"`
	EnabledEvents         []string    `json:"enabled_events"`
	LastDigestFingerprint *string     `json:"last_digest_fingerprint,omitempty"`
	LastDeliveredAt       *time.Time  `json:"last_delivered_at,omitempty"`
	CreatedAt             time.Time   `json:"created_at"`
	UpdatedAt             time.Time   `json:"updated_at"`
}

// UserSlackLink mirrors public.user_slack_links.
type UserSlackLink struct {
	ID                uuid.UUID       `json:"id"`
	WorkspaceID       uuid.UUID       `json:"workspace_id"`
	UserID            uuid.UUID       `json:"user_id"`
	SlackTeamID       string          `json:"slack_team_id"`
	SlackUserID       string          `json:"slack_user_id"`
	SlackEmail        string          `json:"slack_email"`
	SlackDisplayName  string          `json:"slack_display_name"`
	Status            string          `json:"status"` // linked | ambiguous | unlinked | needs_setup
	CandidateProfiles json.RawMessage `json:"candidate_profiles_json"`
	VerifiedAt        *time.Time      `json:"verified_at,omitempty"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

// ListPRFilter constrains PR queries in ListPRs and SavedView evaluations.
type ListPRFilter struct {
	RepositoryID  *uuid.UUID
	State         string
	Workflow      string
	Priority      string
	Author        string
	Search        string
	CloseOnly     bool
	Limit         int
	Offset        int
}
