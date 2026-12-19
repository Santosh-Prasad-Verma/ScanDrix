package verify

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// VerifyOutcome enumerates the adversarial 10 outcomes + in_progress in migrations/110_wave6_verify.sql.
type VerifyOutcome string

const (
	OutcomeInProgress      VerifyOutcome = "in_progress"
	OutcomeBugs            VerifyOutcome = "bugs"
	OutcomeBlocked         VerifyOutcome = "blocked"
	OutcomeBlockers        VerifyOutcome = "blockers"
	OutcomeFailed          VerifyOutcome = "failed"
	OutcomePassed          VerifyOutcome = "passed"
	OutcomeInconclusive    VerifyOutcome = "inconclusive"
	OutcomeUnsupported     VerifyOutcome = "unsupported"
	OutcomeSkipped         VerifyOutcome = "skipped"
	OutcomeSuperseded      VerifyOutcome = "superseded"
	OutcomeGeneratedNotRun VerifyOutcome = "generated_not_run"
)

// VerifyStage enumerates the 9 ordered stages of verify_runs.
type VerifyStage string

const (
	StageQueued         VerifyStage = "queued"
	StageInspecting     VerifyStage = "inspecting"
	StagePreparing      VerifyStage = "preparing"
	StagePlanning       VerifyStage = "planning"
	StageScenariosReady VerifyStage = "scenarios_ready"
	StageTesting        VerifyStage = "testing"
	StageAggregating    VerifyStage = "aggregating"
	StagePublishing     VerifyStage = "publishing"
	StageDone           VerifyStage = "done"
)

// VerifyRepoConfig mirrors public.verify_repo_configs.
type VerifyRepoConfig struct {
	RepositoryID         uuid.UUID `json:"repository_id"`
	WorkspaceID          uuid.UUID `json:"workspace_id"`
	EnvironmentID        uuid.UUID `json:"environment_id"`
	DefaultJourneyBranch string    `json:"default_journey_branch"`
	TestInstructions     *string   `json:"test_instructions,omitempty"`
	PRTestingEnabled     bool      `json:"pr_testing_enabled"`
	AutoVerifyOnOpen     bool      `json:"auto_verify_on_open"`
	AutoVerifyOnPush     bool      `json:"auto_verify_on_push"`
	CustomSelectionRules *string   `json:"custom_selection_rules,omitempty"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// JourneyStep defines a declarative browser interaction step for Playwright/Verify.
type JourneyStep struct {
	Action   string `json:"action"` // goto | click | fill | press | assert_text | assert_status | snapshot | wait
	Selector string `json:"selector,omitempty"`
	Role     string `json:"role,omitempty"`
	Name     string `json:"name,omitempty"`
	Value    string `json:"value,omitempty"`
	URL      string `json:"url,omitempty"`
}

// UserJourney mirrors public.verify_user_journeys.
type UserJourney struct {
	ID           uuid.UUID     `json:"id"`
	WorkspaceID  uuid.UUID     `json:"workspace_id"`
	RepositoryID uuid.UUID     `json:"repository_id"`
	Title        string        `json:"title"`
	Persona      string        `json:"persona"`
	Goal         string        `json:"goal"`
	Steps        []JourneyStep `json:"steps_json"`
	Assertions   []string      `json:"assertions_json"`
	SourceKind   string        `json:"source_kind"` // auto_discovered | manual
	Status       string        `json:"status"`      // draft | active | archived
	CreatedBy    *uuid.UUID    `json:"created_by,omitempty"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

// VerifySchedule mirrors public.verify_schedules.
type VerifySchedule struct {
	ID                 uuid.UUID       `json:"id"`
	WorkspaceID        uuid.UUID       `json:"workspace_id"`
	RepositoryID       uuid.UUID       `json:"repository_id"`
	Branch             string          `json:"branch"`
	EnvironmentID      uuid.UUID       `json:"environment_id"`
	JourneyIDs         []uuid.UUID     `json:"journey_ids"`
	CronExpr           string          `json:"cron_expr"`
	Timezone           string          `json:"timezone"`
	AutoTicketProvider *string         `json:"auto_ticket_provider,omitempty"` // jira | linear
	AutoTicketConfig   json.RawMessage `json:"auto_ticket_config,omitempty"`
	Enabled            bool            `json:"enabled"`
	NextRunAt          *time.Time      `json:"next_run_at,omitempty"`
	LastRunAt          *time.Time      `json:"last_run_at,omitempty"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// VerifyRun mirrors public.verify_runs.
type VerifyRun struct {
	ID                   uuid.UUID     `json:"id"`
	WorkspaceID          uuid.UUID     `json:"workspace_id"`
	RepositoryID         uuid.UUID     `json:"repository_id"`
	RunType              string        `json:"run_type"` // pull_request | user_journey | local_cli
	EnvironmentID        uuid.UUID     `json:"environment_id"`
	PRID                 *uuid.UUID    `json:"pr_id,omitempty"`
	PullNumber           *int          `json:"pull_number,omitempty"`
	CommitSHA            string        `json:"commit_sha"`
	BaseSHA              *string       `json:"base_sha,omitempty"`
	TriggerSource        string        `json:"trigger_source"`
	TriggeredByUserID    *uuid.UUID    `json:"triggered_by_user_id,omitempty"`
	TriggerCommentID     *string       `json:"trigger_comment_id,omitempty"`
	SteeringInstructions *string       `json:"steering_instructions,omitempty"`
	WorkflowID           string        `json:"workflow_id"`
	Stage                VerifyStage   `json:"stage"`
	Outcome              VerifyOutcome `json:"outcome"`
	ActionBudgetLimit    int           `json:"action_budget_limit"`
	ActionBudgetUsed     int           `json:"action_budget_used"`
	PRCommentID          *string       `json:"pr_comment_id,omitempty"`
	ErrorSummary         *string       `json:"error_summary,omitempty"`
	StartedAt            *time.Time    `json:"started_at,omitempty"`
	CompletedAt          *time.Time    `json:"completed_at,omitempty"`
	CreatedAt            time.Time     `json:"created_at"`
	UpdatedAt            time.Time     `json:"updated_at"`
}

// VerifyScenario mirrors public.verify_scenarios.
type VerifyScenario struct {
	ID           uuid.UUID     `json:"id"`
	WorkspaceID  uuid.UUID     `json:"workspace_id"`
	RepositoryID uuid.UUID     `json:"repository_id"`
	PRID         *uuid.UUID    `json:"pr_id,omitempty"`
	PullNumber   *int          `json:"pull_number,omitempty"`
	JourneyID    *uuid.UUID    `json:"journey_id,omitempty"`
	Title        string        `json:"title"`
	Goal         string        `json:"goal"`
	Steps        []JourneyStep `json:"steps_json"`
	Assertions   []string      `json:"assertions_json"`
	Origin       string        `json:"origin"` // generated | user_edited | user_added | journey_snapshot
	ActiveOnPR   bool          `json:"active_on_pr"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

// TimelineMarker captures FFprobe keyframe / event timestamps synced to video playback.
type TimelineMarker struct {
	TimeSec     float64 `json:"time_sec"`
	Label       string  `json:"label"`
	Kind        string  `json:"kind"` // action | error | assertion | keyframe
	ActionIndex int     `json:"action_index,omitempty"`
}

// HTTPTraceEntry records redacted network request/response telemetry captured during QA execution.
type HTTPTraceEntry struct {
	Method     string `json:"method"`
	URL        string `json:"url"`
	Status     int    `json:"status"`
	DurationMs int64  `json:"duration_ms"`
	ErrorText  string `json:"error_text,omitempty"`
}

// ScenarioExecution mirrors public.verify_scenario_executions.
type ScenarioExecution struct {
	ID                uuid.UUID        `json:"id"`
	WorkspaceID       uuid.UUID        `json:"workspace_id"`
	RunID             uuid.UUID        `json:"run_id"`
	ScenarioID        uuid.UUID        `json:"scenario_id"`
	Outcome           VerifyOutcome    `json:"outcome"`
	RunSummary        *string          `json:"run_summary,omitempty"`
	FixPromptMD       *string          `json:"fix_prompt_md,omitempty"`
	ActionsUsed       int              `json:"actions_used"`
	FullVideoKey      *string          `json:"full_video_key,omitempty"`
	ShortenedVideoKey *string          `json:"shortened_video_key,omitempty"`
	TimelineMarkers   []TimelineMarker `json:"timeline_markers_json"`
	Screenshots       []string         `json:"screenshots_json"`
	APIRequests       []HTTPTraceEntry `json:"api_requests_json"`
	TextArtifacts     []string         `json:"text_artifacts_json"`
	CreatedAt         time.Time        `json:"created_at"`
	UpdatedAt         time.Time        `json:"updated_at"`

	// Ephemeral 5-minute CMEK pre-signed media URLs attached dynamically on API read.
	FullVideoPresignedURL      *string `json:"full_video_presigned_url,omitempty"`
	ShortenedVideoPresignedURL *string `json:"shortened_video_presigned_url,omitempty"`
}

// VerifyFinding mirrors public.verify_findings.
type VerifyFinding struct {
	ID                   uuid.UUID     `json:"id"`
	WorkspaceID          uuid.UUID     `json:"workspace_id"`
	RepositoryID         uuid.UUID     `json:"repository_id"`
	ScopeKind            string        `json:"scope_kind"` // pull_request | repository_journey
	Branch               *string       `json:"branch,omitempty"`
	EnvironmentID        *uuid.UUID    `json:"environment_id,omitempty"`
	JourneyID            *uuid.UUID    `json:"journey_id,omitempty"`
	FindingType          string        `json:"finding_type"` // bug | blocker
	DedupSignature       *string       `json:"dedup_signature,omitempty"`
	Title                string        `json:"title"`
	Description          string        `json:"description"`
	ExpectedBehavior     *string       `json:"expected_behavior,omitempty"`
	ActualBehavior       *string       `json:"actual_behavior,omitempty"`
	ReproSteps           []JourneyStep `json:"repro_steps_json,omitempty"`
	BlockerImpact        *string       `json:"blocker_impact,omitempty"`
	BlockedTasks         []string      `json:"blocked_tasks_json,omitempty"`
	SuggestedRemediation *string       `json:"suggested_remediation,omitempty"`
	Status               string        `json:"status"` // open | closed
	OccurrenceCount      int           `json:"occurrence_count"`
	FirstRunID           uuid.UUID     `json:"first_run_id"`
	LastRunID            uuid.UUID     `json:"last_run_id"`
	LatestExecutionID    uuid.UUID     `json:"latest_execution_id"`
	ExternalTicketRef    *string       `json:"external_ticket_ref,omitempty"`
	CreatedAt            time.Time     `json:"created_at"`
	UpdatedAt            time.Time     `json:"updated_at"`
}
