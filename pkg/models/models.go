package models

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ═══════════════════════════════════════════════════════════════
// 1. TENANCY & IDENTITY MODELS (Workspace, UserRole & AccountProfile)
// ═══════════════════════════════════════════════════════════════

// TenantStatus represents the operational lifecycle state of an organization workspace.
type TenantStatus string

const (
	TenantStatusActive    TenantStatus = "ACTIVE"
	TenantStatusSuspended TenantStatus = "SUSPENDED"
	TenantStatusPending   TenantStatus = "PENDING"
)

// Workspace represents an enterprise organization boundary isolating code, policies, and audit data.
type Workspace struct {
	ID                   uuid.UUID    `json:"id" db:"id"`
	Slug                 string       `json:"slug" db:"slug"`
	Name                 string       `json:"name" db:"name"`
	Status               TenantStatus `json:"status" db:"status"`
	ZeroRetentionEnabled bool         `json:"zero_retention_enabled" db:"zero_retention_enabled"`
	EnforceMFA           bool         `json:"enforce_mfa" db:"enforce_mfa"`
	GLBBSandboxEnabled   bool         `json:"gl_bb_sandbox_enabled" db:"gl_bb_sandbox_enabled"`
	SandboxPaused        bool         `json:"sandbox_paused" db:"sandbox_paused"`
	SandboxPausedReason  string       `json:"sandbox_paused_reason,omitempty" db:"sandbox_paused_reason"`
	CreatedAt            time.Time    `json:"created_at" db:"created_at"`
	UpdatedAt            time.Time    `json:"updated_at" db:"updated_at"`
}

// UserRole defines access permissions within a workspace.
type UserRole string

const (
	RoleOwner  UserRole = "OWNER"
	RoleAdmin  UserRole = "ADMIN"
	RoleMember UserRole = "MEMBER"
	RoleViewer UserRole = "VIEWER"
)

// AccountProfile represents an authenticated identity provisioned via SSO, OAuth, or local tokens.
type AccountProfile struct {
	ID          uuid.UUID `json:"id" db:"id"`
	WorkspaceID uuid.UUID `json:"workspace_id" db:"workspace_id"`
	Email       string    `json:"email" db:"email"`
	DisplayName string    `json:"display_name" db:"display_name"`
	AvatarURL   string    `json:"avatarUrl,omitempty" db:"avatar_url"`
	Role        UserRole  `json:"role" db:"role"`
	CreatedAt   time.Time `json:"created_at" db:"created_at"`
	UpdatedAt   time.Time `json:"updated_at" db:"updated_at"`
}

// ═══════════════════════════════════════════════════════════════
// 2. SOURCE CONTROL & CODE REVIEW RUNS (SCMProvider, TrackedRepository & PullRequestReview)
// ═══════════════════════════════════════════════════════════════

// SCMProvider enumerates supported source control management platforms.
type SCMProvider string

const (
	ProviderGitHub    SCMProvider = "github"
	ProviderGitLab    SCMProvider = "gitlab"
	ProviderBitbucket SCMProvider = "bitbucket"
	ProviderAzure     SCMProvider = "azure"
	ProviderForgejo   SCMProvider = "forgejo"

	// SCMProvider aliases for domain contracts
	SCMProviderGitHub      = ProviderGitHub
	SCMProviderGitLab      = ProviderGitLab
	SCMProviderBitbucket   = ProviderBitbucket
	SCMProviderAzureDevOps = ProviderAzure
	SCMProviderForgejo     = ProviderForgejo
)

// TrackedRepository represents a Git repository monitored for automated pull request assurance.
type TrackedRepository struct {
	ID            uuid.UUID   `json:"id" db:"id"`
	WorkspaceID   uuid.UUID   `json:"workspace_id" db:"workspace_id"`
	Provider      SCMProvider `json:"provider" db:"provider"`
	ExternalID    string      `json:"external_id" db:"external_id"`
	NamespacePath string      `json:"namespace_path" db:"namespace_path"`
	DefaultBranch string      `json:"default_branch" db:"default_branch"`
	IsActive      bool        `json:"is_active" db:"is_active"`
	CreatedAt     time.Time   `json:"created_at" db:"created_at"`
	UpdatedAt     time.Time   `json:"updated_at" db:"updated_at"`
}

// ReviewState tracks the life-cycle of a pull request code review pipeline execution.
type ReviewState string

const (
	ReviewStateReceived   ReviewState = "RECEIVED"
	ReviewStateQueued     ReviewState = "QUEUED"
	ReviewStateProcessing ReviewState = "PROCESSING"
	ReviewStateCompleted  ReviewState = "COMPLETED"
	ReviewStateFailed     ReviewState = "FAILED"
	ReviewStateSkipped    ReviewState = "SKIPPED"
)

// PullRequestReview holds metadata and execution state for a PR review run.
type PullRequestReview struct {
	ID               uuid.UUID       `json:"id" db:"id"`
	WorkspaceID      uuid.UUID       `json:"workspace_id" db:"workspace_id"`
	RepositoryID     uuid.UUID       `json:"repository_id" db:"repository_id"`
	PullNumber       int             `json:"pull_number" db:"pull_number"`
	Title            string          `json:"title" db:"title"`
	HeadSHA          string          `json:"head_sha" db:"head_sha"`
	BaseSHA          string          `json:"base_sha" db:"base_sha"`
	AuthorUsername   string          `json:"author_username" db:"author_username"`
	State            ReviewState     `json:"state" db:"state"`
	FindingsCount    int             `json:"findings_count" db:"findings_count"`
	BehaviorAnalysis json.RawMessage `json:"behavior_analysis,omitempty" db:"behavior_analysis"`
	CreatedAt        time.Time       `json:"created_at" db:"created_at"`
	CompletedAt      *time.Time      `json:"completed_at,omitempty" db:"completed_at"`
}

// WorkflowJobRecord models a queued or running workflow task.
type WorkflowJobRecord struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"` // "queued" | "running" | "completed" | "failed"
	Progress  int       `json:"progress"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// WorkflowJobDetailRecord provides extended stage diagnostics for a workflow job.
type WorkflowJobDetailRecord struct {
	WorkflowJobRecord
	CurrentStage string   `json:"currentStage"`
	Stages       []string `json:"stages"`
	Error        string   `json:"error,omitempty"`
}

// WorkflowQueueMetricsRecord summarizes queue throughput and consumer health.
type WorkflowQueueMetricsRecord struct {
	ActiveJobs    int `json:"activeJobs"`
	WaitingJobs   int `json:"waitingJobs"`
	Completed24h  int `json:"completed24h"`
	Failed24h     int `json:"failed24h"`
	AvgDurationMs int `json:"avgDurationMs"`
}

// ═══════════════════════════════════════════════════════════════
// 3. SECURITY FINDINGS & SEVERITY TAXONOMY (FindingSeverity & CodeFinding)
// ═══════════════════════════════════════════════════════════════

// FindingSeverity categorizes the impact of an identified code issue.
type FindingSeverity string

const (
	SeverityCritical FindingSeverity = "CRITICAL"
	SeverityHigh     FindingSeverity = "HIGH"
	SeverityMedium   FindingSeverity = "MEDIUM"
	SeverityLow      FindingSeverity = "LOW"
	SeverityInfo     FindingSeverity = "INFO"
)

// FindingEvidence carries deterministic deliberation, verifier, and AST evidence spans (Rule 2.7: Confidence nil when unmeasured).
type FindingEvidence struct {
	RuleID              string   `json:"ruleId,omitempty"`
	VerifierVerdict     string   `json:"verifierVerdict,omitempty"`
	Confidence          *float64 `json:"confidence"`
	Unavailable         []string `json:"unavailable,omitempty"`
	ASTSpans            []string `json:"astSpans,omitempty"`
	DeliberationSummary string   `json:"deliberationSummary,omitempty"`
}

// CodeFinding represents an individual actionable recommendation generated during review.
type CodeFinding struct {
	ID            uuid.UUID        `json:"id" db:"id"`
	ReviewID      uuid.UUID        `json:"review_id" db:"review_id"`
	WorkspaceID   uuid.UUID        `json:"workspace_id" db:"workspace_id"`
	FilePath      string           `json:"file_path" db:"file_path"`
	StartLine     int              `json:"start_line" db:"start_line"`
	EndLine       int              `json:"end_line" db:"end_line"`
	Severity      FindingSeverity  `json:"severity" db:"severity"`
	Category      string           `json:"category" db:"category"`
	Title         string           `json:"title" db:"title"`
	Description   string           `json:"description" db:"description"`
	Remediation   string           `json:"remediation" db:"remediation"`
	SuggestedDiff string           `json:"suggested_diff,omitempty" db:"suggested_diff"`
	ExistingCode  string           `json:"existing_code,omitempty" db:"-"`
	Fingerprint   string           `json:"fingerprint" db:"fingerprint"`
	Evidence      *FindingEvidence `json:"evidence,omitempty" db:"-"`
	CreatedAt     time.Time        `json:"created_at" db:"created_at"`
}

// ═══════════════════════════════════════════════════════════════
// 4. ASYNCHRONOUS RELAY & OUTBOX (OutboxStatus & OutboxRecord)
// ═══════════════════════════════════════════════════════════════

// OutboxStatus defines processing states for the transactional outbox pattern.
type OutboxStatus string

const (
	OutboxPending   OutboxStatus = "PENDING"
	OutboxPublished OutboxStatus = "PUBLISHED"
	OutboxFailed    OutboxStatus = "FAILED"
)

// OutboxRecord holds events published asynchronously via RabbitMQ.
type OutboxRecord struct {
	ID          uuid.UUID    `json:"id" db:"id"`
	WorkspaceID uuid.UUID    `json:"workspace_id" db:"workspace_id"`
	EventType   string       `json:"event_type" db:"event_type"`
	Payload     []byte       `json:"payload" db:"payload"`
	Status      OutboxStatus `json:"status" db:"status"`
	RetryCount  int          `json:"retry_count" db:"retry_count"`
	LastError   string       `json:"last_error,omitempty" db:"last_error"`
	CreatedAt   time.Time    `json:"created_at" db:"created_at"`
	PublishedAt *time.Time   `json:"published_at,omitempty" db:"published_at"`
}

// ═══════════════════════════════════════════════════════════════
// 5. RULES ENGINE & SEMANTIC VECTORS (FineTuningVector, ReviewRule & RepoRuleOverride)
// ═══════════════════════════════════════════════════════════════

// FineTuningVector stores semantic embedding vectors for rules and code suggestions.
type FineTuningVector struct {
	ID             uuid.UUID  `json:"id" db:"id"`
	WorkspaceID    uuid.UUID  `json:"workspace_id" db:"workspace_id"`
	RuleID         *uuid.UUID `json:"rule_id,omitempty" db:"rule_id"`
	EntityType     string     `json:"entity_type" db:"entity_type"`
	EmbeddingModel string     `json:"embedding_model" db:"embedding_model"`
	EmbeddingDim   int        `json:"embedding_dim" db:"embedding_dim"`
	ContentHash    string     `json:"content_hash" db:"content_hash"`
	RawContent     string     `json:"raw_content" db:"raw_content"`
	CreatedAt      time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at" db:"updated_at"`
}

// BillingSeatAllocation tracks seat consumption and feature allowances per organization.
type BillingSeatAllocation struct {
	ID             uuid.UUID  `json:"id" db:"id"`
	WorkspaceID    uuid.UUID  `json:"workspace_id" db:"workspace_id"`
	Tier           string     `json:"tier" db:"tier"`
	MaxSeats       int        `json:"max_seats" db:"max_seats"`
	AllocatedSeats int        `json:"allocated_seats" db:"allocated_seats"`
	BYOKEnabled    bool       `json:"byok_enabled" db:"byok_enabled"`
	DORAEnabled    bool       `json:"dora_enabled" db:"dora_enabled"`
	ActiveUntil    *time.Time `json:"active_until,omitempty" db:"active_until"`
	CreatedAt      time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at" db:"updated_at"`
}

// RepoRuleOverride configures per-repository rule adjustments and severity thresholds.
type RepoRuleOverride struct {
	ID                 uuid.UUID       `json:"id" db:"id"`
	WorkspaceID        uuid.UUID       `json:"workspace_id" db:"workspace_id"`
	RepositoryID       uuid.UUID       `json:"repository_id" db:"repository_id"`
	RuleName           string          `json:"rule_name" db:"rule_name"`
	Disabled           bool            `json:"disabled" db:"disabled"`
	OverriddenSeverity FindingSeverity `json:"overridden_severity,omitempty" db:"overridden_severity"`
	CustomPathGlobs    []string        `json:"custom_path_globs,omitempty" db:"custom_path_globs"`
	CreatedAt          time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at" db:"updated_at"`
}

// ReviewRule represents an enterprise custom Drixy/ScanDrix review rule in PostgreSQL.
type ReviewRule struct {
	ID           uuid.UUID       `json:"id" db:"id"`
	WorkspaceID  uuid.UUID       `json:"workspace_id" db:"workspace_id"`
	RepositoryID *uuid.UUID      `json:"repository_id,omitempty" db:"repository_id"`
	Name         string          `json:"name" db:"name"`
	Description  string          `json:"description" db:"description"`
	Severity     FindingSeverity `json:"severity" db:"severity"`
	RuleType     string          `json:"rule_type" db:"rule_type"`
	RuleContent  string          `json:"rule_content" db:"rule_content"`
	PathPattern  string          `json:"path_pattern,omitempty"`
	Remediation  string          `json:"remediation,omitempty"`
	IsEnabled    bool            `json:"is_enabled" db:"is_enabled"`
	CreatedAt    time.Time       `json:"created_at" db:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at" db:"updated_at"`
}

// ═══════════════════════════════════════════════════════════════
// 6. TEAMS, INTEGRATIONS & AUDIT LOGS (Team, IntegrationConnection & AuditLogRecord)
// ═══════════════════════════════════════════════════════════════

// Team represents a group of developers within a workspace.
type Team struct {
	ID          uuid.UUID `json:"id" db:"id"`
	WorkspaceID uuid.UUID `json:"workspace_id" db:"workspace_id"`
	Name        string    `json:"name" db:"name"`
	Description string    `json:"description" db:"description"`
	CreatedAt   time.Time `json:"created_at" db:"created_at"`
	UpdatedAt   time.Time `json:"updated_at" db:"updated_at"`
}

// TeamMember represents a user membership inside a team.
type TeamMember struct {
	ID        uuid.UUID `json:"id" db:"id"`
	TeamID    uuid.UUID `json:"team_id" db:"team_id"`
	UserID    uuid.UUID `json:"user_id" db:"user_id"`
	Email     string    `json:"email" db:"email"`
	Name      string    `json:"name,omitempty" db:"name"`
	Avatar    string    `json:"avatar,omitempty" db:"avatar"`
	Role      string    `json:"role" db:"role"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
}

// NotificationChannel represents an alert destination for security reviews.
type NotificationChannel struct {
	ID          uuid.UUID       `json:"id" db:"id"`
	WorkspaceID uuid.UUID       `json:"workspace_id" db:"workspace_id"`
	Type        string          `json:"type" db:"type"`
	Target      string          `json:"target" db:"target"`
	Severity    FindingSeverity `json:"severity" db:"severity"`
	Enabled     bool            `json:"enabled" db:"enabled"`
	CreatedAt   time.Time       `json:"created_at" db:"created_at"`
}

// IntegrationConnection represents an active connection to an SCM platform.
type IntegrationConnection struct {
	ID                uuid.UUID   `json:"id" db:"id"`
	WorkspaceID       uuid.UUID   `json:"workspace_id" db:"workspace_id"`
	Provider          SCMProvider `json:"provider" db:"provider"`
	AccountName       string      `json:"account_name" db:"account_name"`
	ExternalAccountID string      `json:"external_account_id,omitempty" db:"external_account_id"`
	AuthType          string      `json:"auth_type,omitempty" db:"auth_type"`
	InstallationID    int64       `json:"installation_id,omitempty" db:"installation_id"`
	IsConnected       bool        `json:"is_connected" db:"is_connected"`
	AccessTokenEnc    string      `json:"-" db:"access_token_enc"`
	RepoCount         int         `json:"repo_count" db:"repo_count"`
	LastSyncedAt      *time.Time  `json:"last_synced_at,omitempty" db:"last_synced_at"`
	CreatedAt         time.Time   `json:"created_at" db:"created_at"`
	UpdatedAt         time.Time   `json:"updated_at" db:"updated_at"`
}

// FindingFeedback represents developer sentiment on an identified finding.
type FindingFeedback struct {
	ID          uuid.UUID `json:"id" db:"id"`
	WorkspaceID uuid.UUID `json:"workspace_id" db:"workspace_id"`
	FindingID   uuid.UUID `json:"finding_id" db:"finding_id"`
	Sentiment   string    `json:"sentiment" db:"sentiment"`
	Comment     string    `json:"comment" db:"comment"`
	CreatedAt   time.Time `json:"created_at" db:"created_at"`
}

// AuditLogRecord represents an immutable compliance audit record in PostgreSQL.
type AuditLogRecord struct {
	ID          uuid.UUID `json:"id" db:"id"`
	WorkspaceID uuid.UUID `json:"workspace_id" db:"workspace_id"`
	ActorID     string    `json:"actor_id" db:"actor_id"`
	ActorEmail  string    `json:"actor_email" db:"actor_email"`
	IPAddress   string    `json:"ip_address" db:"ip_address"`
	Action      string    `json:"action" db:"action"`
	TargetType  string    `json:"target_type" db:"target_type"`
	TargetID    string    `json:"target_id" db:"target_id"`
	Metadata    []byte    `json:"metadata" db:"metadata"`
	CreatedAt   time.Time `json:"created_at" db:"created_at"`
}

// ═══════════════════════════════════════════════════════════════
// 7. ENTERPRISE BILLING & QUOTAS (TokenUsageRecord, OrganizationLicense & PlanConfiguration)
// ═══════════════════════════════════════════════════════════════

// TokenUsageRecord represents token consumption for a review execution.
type TokenUsageRecord struct {
	ID               uuid.UUID  `json:"id" db:"id"`
	WorkspaceID      uuid.UUID  `json:"workspace_id" db:"workspace_id"`
	ReviewID         *uuid.UUID `json:"review_id,omitempty" db:"review_id"`
	PromptTokens     int64      `json:"prompt_tokens" db:"prompt_tokens"`
	CompletionTokens int64      `json:"completion_tokens" db:"completion_tokens"`
	CostUSD          float64    `json:"cost_usd" db:"cost_usd"`
	CreatedAt        time.Time  `json:"created_at" db:"created_at"`
}

// OrganizationLicense represents an enterprise seat license.
type OrganizationLicense struct {
	ID               uuid.UUID `json:"id" db:"id"`
	WorkspaceID      uuid.UUID `json:"workspace_id" db:"workspace_id"`
	LicenseKey       string    `json:"license_key" db:"license_key"`
	OrganizationName string    `json:"organization_name" db:"organization_name"`
	PlanTier         string    `json:"plan_tier" db:"plan_tier"`
	TotalSeats       int       `json:"total_seats" db:"total_seats"`
	AllocatedSeats   int       `json:"allocated_seats" db:"allocated_seats"`
	ExpiresAt        time.Time `json:"expires_at" db:"expires_at"`
	IsAirGapped      bool      `json:"is_air_gapped" db:"is_air_gapped"`
	FeaturesEnabled  []string  `json:"features_enabled"`
	ActivatedAt      time.Time `json:"activated_at" db:"activated_at"`
	UpdatedAt        time.Time `json:"updated_at" db:"updated_at"`
}

// LicenseSeatAssignment represents an allocated developer seat bound to an SCM author identity.
type LicenseSeatAssignment struct {
	ID             uuid.UUID  `json:"id" db:"id"`
	WorkspaceID    uuid.UUID  `json:"workspace_id" db:"workspace_id"`
	GitID          string     `json:"gitId" db:"git_id"`
	GitTool        string     `json:"gitTool" db:"git_tool"`
	LicenseStatus  string     `json:"licenseStatus" db:"license_status"`
	AutoRetain     bool       `json:"autoRetain" db:"auto_retain"`
	AssignedAt     time.Time  `json:"assignedAt" db:"assigned_at"`
	LastActivityAt *time.Time `json:"lastActivityAt,omitempty" db:"last_activity_at"`
	CreatedAt      time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at" db:"updated_at"`
}

// BillingTransaction represents a payment or subscription transaction in PostgreSQL.
type BillingTransaction struct {
	ID              uuid.UUID `json:"id" db:"id"`
	WorkspaceID     uuid.UUID `json:"workspace_id" db:"workspace_id"`
	Provider        string    `json:"provider" db:"provider"`
	OrderID         string    `json:"order_id" db:"order_id"`
	PaymentID       string    `json:"payment_id" db:"payment_id"`
	Signature       string    `json:"signature" db:"signature"`
	Amount          int64     `json:"amount" db:"amount"`
	Currency        string    `json:"currency" db:"currency"`
	PlanTier        string    `json:"plan_tier" db:"plan_tier"`
	BillingInterval string    `json:"billing_interval,omitempty" db:"billing_interval"`
	Quantity        int       `json:"quantity" db:"quantity"`
	Status          string    `json:"status" db:"status"`
	Receipt         string    `json:"receipt" db:"receipt"`
	IdempotencyKey  string    `json:"idempotency_key,omitempty" db:"idempotency_key"`
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time `json:"updated_at" db:"updated_at"`
}

// PlanConfiguration defines database-driven pricing, quotas, models and features.
type PlanConfiguration struct {
	Tier        string `json:"tier" db:"tier"`
	DisplayName string `json:"display_name" db:"display_name"`
	AmountINR   int64  `json:"amount_inr" db:"amount_inr"`
	AmountUSD   int64  `json:"amount_usd" db:"amount_usd"`
	// AnnualAmountINR and AnnualAmountUSD are pointers because a tier may have no
	// annual price. Tiers that cannot be sold through checkout, and the free tier,
	// leave them nil, and the client renders "not offered" for that term. They are
	// never derived from the monthly amount: a guessed annual figure would be a
	// fabricated price that a customer could be charged.
	AnnualAmountINR      *int64 `json:"annual_amount_inr" db:"annual_amount_inr"`
	AnnualAmountUSD      *int64 `json:"annual_amount_usd" db:"annual_amount_usd"`
	MonthlyTokens        int64  `json:"monthly_tokens" db:"monthly_tokens"`
	BurstLimitPerMin     int64  `json:"burst_limit_per_min" db:"burst_limit_per_min"`
	MaxSeats             int    `json:"max_seats" db:"max_seats"`
	MaxRepositories      int    `json:"max_repositories" db:"max_repositories"`
	MaxConcurrentReviews int    `json:"max_concurrent_reviews" db:"max_concurrent_reviews"`
	BYOKAllowed          bool   `json:"byok_allowed" db:"byok_allowed"`
	// SortOrder is the explicit ascending display order for public pricing
	// surfaces. It is NOT derived from AmountINR: a discount or a currency
	// re-denomination must never reorder the pricing table.
	SortOrder int `json:"sort_order" db:"sort_order"`
	// SelfServe is false for tiers that cannot be bought through checkout and
	// must be quoted instead (Enterprise).
	SelfServe       bool      `json:"self_serve" db:"self_serve"`
	AllocatedModels []string  `json:"allocated_models"`
	FeaturesEnabled []string  `json:"features_enabled"`
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time `json:"updated_at" db:"updated_at"`
}

// WorkspacePlanDetails holds real-time plan status and database-aggregated token usage.
type WorkspacePlanDetails struct {
	WorkspaceID          uuid.UUID            `json:"workspace_id"`
	PlanTier             string               `json:"plan_tier"`
	OrganizationName     string               `json:"organization_name"`
	TotalSeats           int                  `json:"total_seats"`
	AllocatedSeats       int                  `json:"allocated_seats"`
	ExpiresAt            time.Time            `json:"expires_at"`
	MonthlyTokenLimit    int64                `json:"monthly_token_limit"`
	MonthlyTokensUsed    int64                `json:"monthly_tokens_used"`
	BurstLimitPerMin     int64                `json:"burst_limit_per_min"`
	BurstTokensUsed      int64                `json:"burst_tokens_used"`
	AllocatedModels      []string             `json:"allocated_models"`
	FeaturesEnabled      []string             `json:"features_enabled"`
	MaxConcurrentReviews int                  `json:"max_concurrent_reviews"`
	BYOKAllowed          bool                 `json:"byok_allowed"`
	SubscriptionStatus   string               `json:"subscription_status"` // "ACTIVE", "GRACE_PERIOD", "EXPIRED"
	IsExpired            bool                 `json:"is_expired"`
	RecentTransactions   []BillingTransaction `json:"recent_transactions,omitempty"`
}

// ═══════════════════════════════════════════════════════════════
// 8. CLI KEYS & HARDWARE DEVICE QUOTAS (CockpitMetrics, TeamCLIKey & CLIDevice)
// ═══════════════════════════════════════════════════════════════

// CockpitMetrics provides real aggregated executive security and engineering KPIs.
// CockpitMetrics represents executive security dashboard stats.
//
// In compliance with AGENTS.md Rule 2.7, a metric is either computed from real
// data or absent. PassRatePercentage is a *float64 precisely so a consumer
// cannot mistake "no reviews yet" for "a perfect score" — the previous value
// type defaulted to 100.0 for an empty workspace and on database errors
// (AUDIT_REMEDIATION.md F-07). Unavailable carries the reason, using the
// documented codes: no_data_source, no_defined_formula, insufficient_data.
type CockpitMetrics struct {
	TotalReviews       int      `json:"total_reviews"`
	TotalFindings      int      `json:"total_findings"`
	CriticalFindings   int      `json:"critical_findings"`
	HighFindings       int      `json:"high_findings"`
	PassRatePercentage *float64 `json:"pass_rate_percentage"`
	ActiveRepositories int      `json:"active_repositories"`
	TotalDevelopers    int      `json:"total_developers"`

	// Unavailable lists, by field name, the metrics that could not be computed
	// and why. Empty means every metric is real.
	Unavailable []string `json:"unavailable,omitempty"`
}

// TeamCLIKey represents an active or revoked CLI API key in PostgreSQL.
type TeamCLIKey struct {
	ID          uuid.UUID  `json:"id" db:"uuid"`
	WorkspaceID *uuid.UUID `json:"workspace_id,omitempty" db:"workspace_id"`
	TeamID      *uuid.UUID `json:"team_id,omitempty" db:"team_id"`
	Name        string     `json:"name" db:"name"`
	KeyHash     string     `json:"-" db:"keyHash"`
	KeyPrefix   string     `json:"key_prefix" db:"keyPrefix"`
	Active      bool       `json:"active" db:"active"`
	Config      []byte     `json:"config,omitempty" db:"config"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty" db:"lastUsedAt"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty" db:"expiresAt"`
	CreatedAt   time.Time  `json:"created_at" db:"createdAt"`
	UpdatedAt   time.Time  `json:"updated_at" db:"updatedAt"`
}

// CLIDevice tracks an authorized physical machine / developer workstation for hardware quota limits.
type CLIDevice struct {
	ID              uuid.UUID `json:"id" db:"uuid"`
	WorkspaceID     uuid.UUID `json:"workspace_id" db:"workspace_id"`
	DeviceID        string    `json:"device_id" db:"device_id"`
	DeviceTokenHash string    `json:"-" db:"device_token_hash"`
	UserAgent       string    `json:"user_agent" db:"user_agent"`
	LastSeen        time.Time `json:"last_seen" db:"last_seen_at"`
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
}

// UserRepositoryAssignment defines explicit per-user repository restrictions within a workspace for enterprise RBAC.
type UserRepositoryAssignment struct {
	ID            uuid.UUID   `json:"id" db:"uuid"`
	WorkspaceID   uuid.UUID   `json:"workspace_id" db:"workspace_id"`
	UserID        uuid.UUID   `json:"user_id" db:"user_id"`
	RepositoryIDs []uuid.UUID `json:"repository_ids" db:"repository_ids"`
	AssignedBy    string      `json:"assigned_by,omitempty" db:"assigned_by"`
	CreatedAt     time.Time   `json:"created_at" db:"created_at"`
	UpdatedAt     time.Time   `json:"updated_at" db:"updated_at"`
}

// ═══════════════════════════════════════════════════════════════
// 9. PULL REQUEST EXECUTIONS, FACETS & MESSAGES
// ═══════════════════════════════════════════════════════════════

// PullRequestExecutionFilter defines multi-dimensional search criteria.
type PullRequestExecutionFilter struct {
	TeamID             *uuid.UUID `json:"team_id,omitempty"`
	RepositoryID       *uuid.UUID `json:"repository_id,omitempty"`
	RepositoryName     string     `json:"repository_name,omitempty"`
	Limit              int        `json:"limit,omitempty"`
	Page               int        `json:"page,omitempty"`
	PullRequestTitle   string     `json:"pull_request_title,omitempty"`
	PullRequestNumber  *int       `json:"pull_request_number,omitempty"`
	HasSentSuggestions *bool      `json:"has_sent_suggestions,omitempty"`
	AuthorPolicy       string     `json:"author_policy,omitempty"` // "all" | "reviewable" | "excluded"
	Status             string     `json:"status,omitempty"`        // "success" | "error" | "partial_error" | "skipped" | "in_progress" | "pending"
	CreatedAtFrom      *time.Time `json:"created_at_from,omitempty"`
	CreatedAtTo        *time.Time `json:"created_at_to,omitempty"`
	Severity           string     `json:"severity,omitempty"`
	Category           string     `json:"category,omitempty"`
	NeedsAttention     *bool      `json:"needs_attention,omitempty"`
	Author             string     `json:"author,omitempty"`
	AuthorAliases      []string   `json:"author_aliases,omitempty"`
}

// ReviewWarningKind mirrors the pipeline's adaptive-fit countermeasure warning kinds.
type ReviewWarningKind string

const (
	WarningPromptCompacted       ReviewWarningKind = "PROMPT_COMPACTED"
	WarningCallgraphDropped      ReviewWarningKind = "CALLGRAPH_DROPPED"
	WarningHunkHeadersOnly       ReviewWarningKind = "HUNK_HEADERS_ONLY"
	WarningDiffTruncated         ReviewWarningKind = "DIFF_TRUNCATED"
	WarningLowSignalFilesDropped ReviewWarningKind = "LOW_SIGNAL_FILES_DROPPED"
	WarningHeavyPassesSkipped    ReviewWarningKind = "HEAVY_PASSES_SKIPPED"
	WarningProviderFallback      ReviewWarningKind = "PROVIDER_FALLBACK"
)

// ReviewWarning conveys adaptive-fit countermeasure or provider failover details.
type ReviewWarning struct {
	Kind                ReviewWarningKind `json:"kind"`
	Reason              string            `json:"reason"` // "small_context_window" or "provider_failover"
	ContextWindowTokens int               `json:"contextWindowTokens"`
	ModelName           string            `json:"modelName"`
	Detail              string            `json:"detail,omitempty"`
	AgentName           string            `json:"agentName,omitempty"`
}

// CodeReviewTimelineItem represents one stage in a review execution timeline.
type CodeReviewTimelineItem struct {
	UUID       string                 `json:"uuid"`
	CreatedAt  string                 `json:"createdAt"`
	UpdatedAt  string                 `json:"updatedAt"`
	Status     string                 `json:"status"` // "success", "error", "in_progress", "skipped", "partial_error"
	Message    string                 `json:"message"`
	StageName  string                 `json:"stageName,omitempty"`
	StageLabel string                 `json:"stageLabel,omitempty"`
	DurationMs int64                  `json:"durationMs,omitempty"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
	FinishedAt *string                `json:"finishedAt,omitempty"`
}

// FirstSentSuggestion targets the first high-signal finding for direct deep-linking.
type FirstSentSuggestion struct {
	ID       string `json:"id"`
	FilePath string `json:"filePath"`
}

// SuggestionsBreakdown details sent vs filtered vs failed review comments.
type SuggestionsBreakdown struct {
	Sent     int `json:"sent"`
	Filtered int `json:"filtered"`
	Failed   int `json:"failed"`
}

// EnrichedPullRequestExecution represents an enriched PR review run.
type EnrichedPullRequestExecution struct {
	UUID              uuid.UUID `json:"uuid"`
	RepositoryID      string    `json:"repository_id"`
	RepositoryName    string    `json:"repository_name"`
	PullRequestNumber int       `json:"pull_request_number"`
	PullRequestTitle  string    `json:"pull_request_title"`
	Author            string    `json:"author"`
	Status            string    `json:"status"` // "success", "error", "in_progress", etc.
	CreatedAt         time.Time `json:"created_at"`
	// CompletedAt is null while a review is still in flight. The table has no
	// updated_at column, and completed_at was previously being scanned into this
	// slot, which made every unfinished review fail to load.
	CompletedAt        *time.Time               `json:"completed_at,omitempty"`
	ExecutionTimeMs    int64                    `json:"execution_time_ms"`
	SuggestionsCount   int                      `json:"suggestions_count"`
	CriticalCount      int                      `json:"critical_count"`
	HighCount          int                      `json:"high_count"`
	MediumCount        int                      `json:"medium_count"`
	LowCount           int                      `json:"low_count"`
	NeedsAttention     bool                     `json:"needs_attention"`
	HasSentSuggestions bool                     `json:"has_sent_suggestions"`
	HeadSHA            string                   `json:"head_sha,omitempty"`
	BaseSHA            string                   `json:"base_sha,omitempty"`
	HeadBranchRef      string                   `json:"head_branch_ref,omitempty"`
	BaseBranchRef      string                   `json:"base_branch_ref,omitempty"`
	URL                string                   `json:"url,omitempty"`
	Merged             bool                     `json:"merged"`
	Heavy              bool                     `json:"heavy"`
	IsDraft            bool                     `json:"is_draft"`
	ErrorMessage       string                   `json:"error_message,omitempty"`
	FirstSentFinding   *FirstSentSuggestion     `json:"first_sent_suggestion,omitempty"`
	Timeline           []CodeReviewTimelineItem `json:"code_review_timeline,omitempty"`
	ReviewWarnings     []ReviewWarning          `json:"review_warnings,omitempty"`
	SuggestionsDetail  *SuggestionsBreakdown    `json:"suggestions_breakdown,omitempty"`
	BehaviorAnalysis   json.RawMessage          `json:"behavior_analysis,omitempty"`
	Findings           []CodeFinding            `json:"findings,omitempty"`
}

// PaginatedEnrichedPullRequests represents the paginated API response.
type PaginatedEnrichedPullRequests struct {
	Data       []EnrichedPullRequestExecution `json:"data"`
	Total      int                            `json:"total"`
	Page       int                            `json:"page"`
	Limit      int                            `json:"limit"`
	TotalPages int                            `json:"total_pages"`
}

// PullRequestsDailyDigest represents daily PR status counts.
type PullRequestsDailyDigest struct {
	ReviewedCount       int `json:"reviewed_count"`
	NeedsAttentionCount int `json:"needs_attention_count"`
	ErroredCount        int `json:"errored_count"`
	AwaitingCount       int `json:"awaiting_count"`
}

// PullRequestsFacets represents segment counts.
type PullRequestsFacets struct {
	All            int `json:"all"`
	NeedsAttention int `json:"needs_attention"`
	Errored        int `json:"errored"`
	Awaiting       int `json:"awaiting"`
	Mine           int `json:"mine"`
}

// PullRequestAuthorSuggestion represents an author suggestion.
type PullRequestAuthorSuggestion struct {
	Author string `json:"author"`
	Count  int    `json:"count"`
}

// AwaitingPullRequest represents an open PR awaiting review.
type AwaitingPullRequest struct {
	RepositoryID      string    `json:"repository_id"`
	RepositoryName    string    `json:"repository_name"`
	PullRequestNumber int       `json:"pull_request_number"`
	PullRequestTitle  string    `json:"pull_request_title"`
	Author            string    `json:"author"`
	CreatedAt         time.Time `json:"created_at"`
	URL               string    `json:"url"`
}

// PullRequestChangedFile is one file touched by a pull request.
//
// Only FilePath is derivable from stored review data: findings are persisted per
// file path, so the set of paths a review touched is known. Change status, line
// counts and the unified patch exist only in the SCM provider's response and are
// not stored, so those fields are pointers and stay nil until the backend fetches
// them live.
//
// A nil means "not measured". It must never be rendered as a zero or as a
// placeholder value — a client cannot tell an invented 0 additions from a real
// one, which is why these are nullable rather than defaulted. The reason each
// field is absent is reported alongside the payload in
// PullRequestChangedFilesResponse.Unavailable.
type PullRequestChangedFile struct {
	FilePath string `json:"file_path"`
	OldPath  string `json:"old_path,omitempty"`

	// Status is "added", "modified" or "removed" when known.
	Status    *string `json:"status"`
	Additions *int    `json:"additions"`
	Deletions *int    `json:"deletions"`
	// Patch is a unified diff. Providers omit it for binary files and for very
	// large diffs, so an empty string is a real provider answer and is distinct
	// from nil, which means the provider was never asked.
	Patch *string `json:"patch"`
}

// PullRequestChangedFilesResponse is the payload for GET /pull-requests/files.
//
// Unavailable names each field that is absent for every file and why, following
// the same contract as the analytics endpoints.
type PullRequestChangedFilesResponse struct {
	Data        []PullRequestChangedFile `json:"data"`
	Unavailable []AnalyticsUnavailable   `json:"unavailable"`
}

// PullRequestMessageStatus defines the active/inactive state of a comment message template.
type PullRequestMessageStatus string

const (
	PRMessageStatusActive   PullRequestMessageStatus = "ACTIVE"
	PRMessageStatusInactive PullRequestMessageStatus = "INACTIVE"
)

// MessageContentWithStatus defines content paired with its enabled status.
type MessageContentWithStatus struct {
	Content string                   `json:"content"`
	Status  PullRequestMessageStatus `json:"status"`
}

// PullRequestMessageSettings represents custom PR review messaging configuration.
type PullRequestMessageSettings struct {
	UUID                 *uuid.UUID                `json:"uuid,omitempty"`
	WorkspaceID          uuid.UUID                 `json:"workspace_id"`
	TeamID               *uuid.UUID                `json:"team_id,omitempty"`
	RepositoryID         *uuid.UUID                `json:"repository_id,omitempty"`
	DirectoryID          string                    `json:"directory_id,omitempty"`
	ConfigLevel          string                    `json:"config_level"` // "global", "repository", "directory"
	StartReviewMessage   MessageContentWithStatus  `json:"start_review_message"`
	EndReviewMessage     *MessageContentWithStatus `json:"end_review_message,omitempty"`
	ErrorReviewMessage   *MessageContentWithStatus `json:"error_review_message,omitempty"`
	HideComments         bool                      `json:"hide_comments"`
	SuggestionCopyPrompt bool                      `json:"suggestion_copy_prompt"`
	CreatedAt            time.Time                 `json:"created_at"`
	UpdatedAt            time.Time                 `json:"updated_at"`
}

// SpendLimitEvaluation represents the month-to-date BYOK spend status.
type SpendLimitEvaluation struct {
	SpentUSD            float64 `json:"spent_usd"`
	LimitUSD            float64 `json:"limit_usd"`
	PercentageUsed      float64 `json:"percentage_used"`
	IsOverLimit         bool    `json:"is_over_limit"`
	MonthlyBudgetUSD    float64 `json:"monthly_budget_usd"`
	AlertThresholdPct   float64 `json:"alert_threshold_pct"`
	NotificationEnabled bool    `json:"notification_enabled"`
}

// ModelPriceInfo represents per-token price resolution.
type ModelPriceInfo struct {
	Provider      string  `json:"provider"`
	Model         string  `json:"model"`
	InputPrice1M  float64 `json:"input_price_1m"`
	OutputPrice1M float64 `json:"output_price_1m"`
	CachedInput1M float64 `json:"cached_input_1m"`
}

// PentestAuditReportRecord persists an autonomous penetration testing and compliance audit run.
type PentestAuditReportRecord struct {
	ID                uuid.UUID `json:"id" db:"id"`
	WorkspaceID       uuid.UUID `json:"workspace_id" db:"workspace_id"`
	TargetURI         string    `json:"target_uri" db:"target_uri"`
	TargetType        string    `json:"target_type" db:"target_type"`
	Mode              string    `json:"mode" db:"mode"`
	PassAssessment    bool      `json:"pass_assessment" db:"pass_assessment"`
	FindingsCount     int       `json:"findings_count" db:"findings_count"`
	CriticalCount     int       `json:"critical_count" db:"critical_count"`
	HighCount         int       `json:"high_count" db:"high_count"`
	MediumCount       int       `json:"medium_count" db:"medium_count"`
	LowCount          int       `json:"low_count" db:"low_count"`
	DurationMs        int64     `json:"duration_ms" db:"duration_ms"`
	ThreatModelDAG    []byte    `json:"threat_model_dag" db:"threat_model_dag"`
	ComplianceMapping []byte    `json:"compliance_mapping" db:"compliance_mapping"`
	AttackTree        []byte    `json:"attack_tree" db:"attack_tree"`
	Summary           string    `json:"summary" db:"summary"`
	ReportMarkdown    string    `json:"report_markdown" db:"report_markdown"`
	CreatedAt         time.Time `json:"created_at" db:"created_at"`
	UpdatedAt         time.Time `json:"updated_at" db:"updated_at"`
}
