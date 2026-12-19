package ide

import (
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	OutboxEventIDEReviewRequested = "ide.review.requested"

	defaultHourlyIDELimit     = 20
	defaultMaxBodyBytes       = 4 << 20 // 4 MiB
	defaultStreamTTL          = 1 * time.Hour
	defaultAuthCodeTTL        = 5 * time.Minute
	defaultRefreshTokenTTL    = 30 * 24 * time.Hour
	sseHeartbeatInterval      = 15 * time.Second
	redisStreamBlockTimeout   = 5 * time.Second
	redisCancelFlagTTL        = 2 * time.Hour
	maxFilesPerIDEReview      = 200
	maxRuleFilesPerIDEReview  = 32
)

// Config resolves runtime limits and allow-lists for the IDE API from environment variables.
type Config struct {
	AllowedRedirectURIs []string
	AuthCodeTTL         time.Duration
	RefreshTokenTTL     time.Duration
	HourlyReviewLimit   int64
	MaxBodyBytes        int64
	StreamTTL           time.Duration
}

// ConfigFromEnv builds IDE configuration from environment variables with safe defaults.
func ConfigFromEnv() Config {
	allowed := []string{
		"vscode://scandrix.scandrix-vscode/auth",
		"vscode-insiders://scandrix.scandrix-vscode/auth",
		"cursor://scandrix.scandrix-vscode/auth",
		"windsurf://scandrix.scandrix-vscode/auth",
		"vscodium://scandrix.scandrix-vscode/auth",
		"antigravity://scandrix.scandrix-vscode/auth",
		"antigravity-ide://scandrix.scandrix-vscode/auth",
		"kiro://scandrix.scandrix-vscode/auth",
		"trae://scandrix.scandrix-vscode/auth",
	}
	if raw := strings.TrimSpace(os.Getenv("IDE_OAUTH_ALLOWED_REDIRECT_URIS")); raw != "" {
		var custom []string
		for _, item := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				custom = append(custom, trimmed)
			}
		}
		if len(custom) > 0 {
			allowed = custom
		}
	}

	return Config{
		AllowedRedirectURIs: allowed,
		AuthCodeTTL:         durationSecondsEnv("IDE_OAUTH_CODE_TTL_SECONDS", defaultAuthCodeTTL),
		RefreshTokenTTL:     durationHoursEnv("IDE_REFRESH_TOKEN_TTL_HOURS", defaultRefreshTokenTTL),
		HourlyReviewLimit:   int64Env("IDE_REVIEW_HOURLY_LIMIT", defaultHourlyIDELimit),
		MaxBodyBytes:        int64Env("IDE_REVIEW_MAX_BODY_BYTES", defaultMaxBodyBytes),
		StreamTTL:           durationSecondsEnv("IDE_STREAM_TTL_SECONDS", defaultStreamTTL),
	}
}

func durationSecondsEnv(key string, fallback time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return fallback
}

func durationHoursEnv(key string, fallback time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return time.Duration(n) * time.Hour
		}
	}
	return fallback
}

func int64Env(key string, fallback int64) int64 {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// ReviewCommitContext carries branch/commit/ticket metadata from the local repo.
type ReviewCommitContext struct {
	RecentMessages []string `json:"recent_messages,omitempty"`
	TicketRefs     []string `json:"ticket_refs,omitempty"`
}

// RepoRuleFile carries a repo-local rule/instruction file (e.g. AGENTS.md, CLAUDE.md, .cursorrules).
type RepoRuleFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ReviewFile represents one changed file submitted from the IDE.
type ReviewFile struct {
	Path          string `json:"path"`
	Status        string `json:"status"` // M | A | D | U | R
	SHA256        string `json:"sha256"`
	Diff          string `json:"diff"`
	Untracked     bool   `json:"untracked"`
	BeforeSnippet string `json:"before_snippet,omitempty"`
	AfterSnippet  string `json:"after_snippet,omitempty"`
}

// CreateReviewRequest is the request payload for POST /v1/ide/reviews.
type CreateReviewRequest struct {
	RepoRemote    string              `json:"repo_remote"`
	Branch        string              `json:"branch"`
	BaseRef       string              `json:"base_ref"`
	BaseSHA       string              `json:"base_sha"`
	HeadSHA       string              `json:"head_sha"`
	Scope         string              `json:"scope"` // all | committed | uncommitted
	CommitContext ReviewCommitContext `json:"commit_context,omitempty"`
	RuleFiles     []RepoRuleFile      `json:"rule_files,omitempty"`
	Files         []ReviewFile        `json:"files"`
}

// OutboxJobPayload is serialized into outbox_events for worker execution.
type OutboxJobPayload struct {
	ReviewID    string              `json:"review_id"`
	WorkspaceID string              `json:"workspace_id"`
	UserID      string              `json:"user_id"`
	UserEmail   string              `json:"user_email"`
	Request     CreateReviewRequest `json:"request"`
}

// StreamSuggestion carries an optional drift-safe code suggestion for one-click apply.
type StreamSuggestion struct {
	BeforeHash  string `json:"before_hash"`
	Replacement string `json:"replacement"`
}

// StreamFindingPayload is the canonical SSE `finding` event payload.
type StreamFindingPayload struct {
	ID           string            `json:"id"`
	ReviewID     string            `json:"review_id"`
	FilePath     string            `json:"file_path"`
	StartLine    int               `json:"start_line"`
	EndLine      int               `json:"end_line"`
	Severity     string            `json:"severity"`
	Category     string            `json:"category"`
	IsNitpick    bool              `json:"is_nitpick"`
	Title        string            `json:"title"`
	BodyMarkdown string            `json:"body_markdown"`
	FixPrompt    string            `json:"fix_prompt"`
	Suggestion   *StreamSuggestion `json:"suggestion,omitempty"`
	BeforeText   string            `json:"before_text,omitempty"`
	AfterText    string            `json:"after_text,omitempty"`
}
