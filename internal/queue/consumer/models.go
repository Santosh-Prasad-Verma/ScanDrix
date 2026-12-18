package consumer

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// ReviewTaskPayload represents the structured task distributed via queue for review execution.
type ReviewTaskPayload struct {
	ID            uuid.UUID          `json:"id,omitempty"`
	TaskID        uuid.UUID          `json:"task_id"`
	EventID       uuid.UUID          `json:"event_id"`
	WorkspaceID   uuid.UUID          `json:"workspace_id"`
	Provider      models.SCMProvider `json:"provider"`
	RepoNamespace string             `json:"repo_namespace"`
	// RepositoryID is the tracked_repositories id. The worker resolves it from
	// RepoNamespace when absent, because pull_request_reviews.repository_id is
	// a foreign key and a review cannot persist without it.
	RepositoryID      uuid.UUID       `json:"repository_id,omitempty"`
	PullRequestNumber int             `json:"pull_request_number"`
	InstallationID    int64           `json:"installation_id,omitempty"`
	HeadSHA           string          `json:"head_sha"`
	BaseSHA           string          `json:"base_sha"`
	Sender            string          `json:"sender"`
	Title             string          `json:"title,omitempty"`
	BaseBranch        string          `json:"base_branch,omitempty"`
	SourceBranch      string          `json:"source_branch,omitempty"`
	IsFork            bool            `json:"is_fork,omitempty"`
	RawDiff           string          `json:"raw_diff,omitempty"`
	CustomRules       string          `json:"custom_rules,omitempty"`
	CheckRunID        int64           `json:"check_run_id,omitempty"`
	Manual            bool            `json:"manual,omitempty"`
	AttemptCount      int             `json:"attempt_count"`
	EnqueuedAt        time.Time       `json:"enqueued_at"`
	EventType         string          `json:"event_type,omitempty"`
	IDEPayload        json.RawMessage `json:"ide_payload,omitempty"`

	// RequiredFeature names a licensed capability this task depends on, if any.
	// The worker passes it to the entitlement gate before doing any work, so a
	// workspace without the entitlement is refused up front rather than after
	// paying for diff fetch, LLM calls and SCM writes.
	//
	// Empty means the task only needs the baseline review, which Community is
	// entitled to. Today no review stage is EE-only, so producers leave this
	// empty; it is data-driven rather than hardcoded so that adding a paid
	// stage cannot silently ship ungated.
	RequiredFeature string `json:"required_feature,omitempty"`
}

// legacyExecutionTaskPayload decodes historical PascalCase review.ExecutionTask JSON records
// emitted into outbox_events before canonical ReviewTaskPayload serialization.
type legacyExecutionTaskPayload struct {
	ReviewID       uuid.UUID          `json:"ReviewID"`
	WorkspaceID    uuid.UUID          `json:"WorkspaceID"`
	RepositoryID   uuid.UUID          `json:"RepositoryID"`
	RepoNamespace  string             `json:"RepoNamespace"`
	PullNumber     int                `json:"PullNumber"`
	Title          string             `json:"Title"`
	HeadSHA        string             `json:"HeadSHA"`
	BaseSHA        string             `json:"BaseSHA"`
	Author         string             `json:"Author"`
	BaseBranch     string             `json:"BaseBranch"`
	RawDiff        string             `json:"RawDiff"`
	CustomRules    string             `json:"CustomRules"`
	CheckRunID     int64              `json:"CheckRunID"`
	InstallationID int64              `json:"InstallationID"`
	Manual         bool               `json:"Manual"`
	Provider       models.SCMProvider `json:"Provider"`
}

// UnmarshalJSON decodes canonical snake_case ReviewTaskPayload payloads as well as
// legacy PascalCase review.ExecutionTask JSON blobs stored in outbox_events.
func (p *ReviewTaskPayload) UnmarshalJSON(data []byte) error {
	type reviewTaskAlias ReviewTaskPayload
	var primary reviewTaskAlias
	if err := json.Unmarshal(data, &primary); err != nil {
		return err
	}
	*p = ReviewTaskPayload(primary)

	var legacy legacyExecutionTaskPayload
	if err := json.Unmarshal(data, &legacy); err == nil {
		if p.TaskID == uuid.Nil && legacy.ReviewID != uuid.Nil {
			p.TaskID = legacy.ReviewID
		}
		if p.WorkspaceID == uuid.Nil && legacy.WorkspaceID != uuid.Nil {
			p.WorkspaceID = legacy.WorkspaceID
		}
		if p.RepositoryID == uuid.Nil && legacy.RepositoryID != uuid.Nil {
			p.RepositoryID = legacy.RepositoryID
		}
		if p.RepoNamespace == "" {
			p.RepoNamespace = legacy.RepoNamespace
		}
		if p.PullRequestNumber == 0 {
			p.PullRequestNumber = legacy.PullNumber
		}
		if p.Title == "" {
			p.Title = legacy.Title
		}
		if p.HeadSHA == "" {
			p.HeadSHA = legacy.HeadSHA
		}
		if p.BaseSHA == "" {
			p.BaseSHA = legacy.BaseSHA
		}
		if p.Sender == "" {
			p.Sender = legacy.Author
		}
		if p.BaseBranch == "" {
			p.BaseBranch = legacy.BaseBranch
		}
		if p.RawDiff == "" {
			p.RawDiff = legacy.RawDiff
		}
		if p.CustomRules == "" {
			p.CustomRules = legacy.CustomRules
		}
		if p.CheckRunID == 0 {
			p.CheckRunID = legacy.CheckRunID
		}
		if p.InstallationID == 0 {
			p.InstallationID = legacy.InstallationID
		}
		if !p.Manual {
			p.Manual = legacy.Manual
		}
		if p.Provider == "" {
			p.Provider = legacy.Provider
		}
	}

	if p.TaskID == uuid.Nil {
		if p.EventID != uuid.Nil {
			p.TaskID = p.EventID
		} else if p.ID != uuid.Nil {
			p.TaskID = p.ID
		}
	}
	if p.EventID == uuid.Nil {
		p.EventID = p.TaskID
	}
	return nil
}

// ConsumerConfig specifies queue connection and concurrency limits.
type ConsumerConfig struct {
	QueueName       string        `json:"queue_name"`
	ConsumerGroupID string        `json:"consumer_group_id,omitempty"`
	DeadLetterQueue string        `json:"dead_letter_queue"`
	MaxRetries      int           `json:"max_retries"` // Default 5
	Concurrency     int           `json:"concurrency"` // Number of parallel workers
	PollInterval    time.Duration `json:"poll_interval"`
	ClaimTTL        time.Duration `json:"claim_ttl"`
}

// TaskStatus classifies task execution outcome.
type TaskStatus string

const (
	TaskStatusSuccess    TaskStatus = "SUCCESS"
	TaskStatusRetry      TaskStatus = "RETRY"
	TaskStatusDeadLetter TaskStatus = "DEAD_LETTER"
	TaskStatusDuplicate  TaskStatus = "DUPLICATE"
	// TaskStatusSkipped marks a task the system deliberately refused to run,
	// such as one an entitlement gate rejected. It is acked, not retried: the
	// refusal is deterministic, so re-queueing it would spend five attempts to
	// reach the same DLQ entry an operator would only have to delete.
	TaskStatusSkipped TaskStatus = "SKIPPED"
)

// TaskExecutionResult logs worker execution telemetry.
type TaskExecutionResult struct {
	TaskID       uuid.UUID     `json:"task_id"`
	Status       TaskStatus    `json:"status"`
	AttemptCount int           `json:"attempt_count"`
	Duration     time.Duration `json:"duration"`
	ErrorMsg     string        `json:"error_msg,omitempty"`
	Timestamp    time.Time     `json:"timestamp"`
}

// WorkerJob encapsulates a task payload and its optional post-execution completion handler.
type WorkerJob struct {
	Task       ReviewTaskPayload
	OnComplete func(res TaskExecutionResult)
}
