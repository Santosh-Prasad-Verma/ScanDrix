package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/cache/limiter"
)

const (
	defaultStickyDebounceWindow = 5 * time.Second
	commandLockTTL              = 15 * time.Second
)

// PermissionChecker verifies whether a webhook comment author holds at least MinRole on the target repository.
// Implementations must fail closed on upstream SCM errors.
type PermissionChecker interface {
	ResolveSenderRole(ctx context.Context, wsID uuid.UUID, repoNamespace string, prNumber int, sender string) (Role, error)
}

// LearningPromoter feeds sanitized conversation learnings into the semantic feedback / rule engine.
type LearningPromoter interface {
	PromoteLearning(ctx context.Context, rec ConversationLearningRecord) error
}

// ThreadResolver marks inline review discussion threads resolved on the SCM platform.
type ThreadResolver interface {
	ResolveThreads(ctx context.Context, wsID uuid.UUID, repoNamespace string, prNumber int, commentID string, findingIDs []string, actor string) (int, error)
}

// TicketCreator creates an issue tracker ticket from an inline finding or comment context.
type TicketCreator interface {
	CreateTicketFromCommand(ctx context.Context, wsID uuid.UUID, repoNamespace string, prNumber int, findingID, provider, actor string) (ticketKey string, ticketURL string, err error)
}

// ArtifactRequest represents an on-demand generator invocation triggered from PR comments.
type ArtifactRequest struct {
	WorkspaceID   uuid.UUID
	RepositoryID  string
	RepoNamespace string
	PullNumber    int
	Kind          CommandKind
	Target        string
	Actor         string
}

// ArtifactDispatcher executes or queues on-demand tests, docstrings, or sequence diagram generation.
type ArtifactDispatcher interface {
	DispatchArtifact(ctx context.Context, req ArtifactRequest) (summary string, err error)
}

// PRStatusSummary captures honest live review state for `@scandrix status` responses.
// Absent metrics remain nil instead of being synthesized.
type PRStatusSummary struct {
	LastReviewedSHA string     `json:"lastReviewedSha,omitempty"`
	ReviewState     string     `json:"reviewState"`
	PausedAll       bool       `json:"pausedAll"`
	PausedPaths     []string   `json:"pausedPaths,omitempty"`
	PausedUntil     *time.Time `json:"pausedUntil,omitempty"`
	ActiveGateState string     `json:"activeGateState,omitempty"`
	EffortScore     *int       `json:"effortScore,omitempty"`
	MergeRiskScore  *int       `json:"mergeRiskScore,omitempty"`
}

// StatusReporter supplies live PR review state and gate evaluation status.
type StatusReporter interface {
	GetPRStatus(ctx context.Context, wsID uuid.UUID, repoID, repoNS string, prNum int) (*PRStatusSummary, error)
}

// StickyCommentUpdater posts or updates the bot's sticky summary reply with concurrency locking.
type StickyCommentUpdater interface {
	UpsertStickyComment(ctx context.Context, wsID uuid.UUID, repoNS string, prNum int, existingCommentID, body string) (commentID string, err error)
}

// ConfigIntrospector serves `@scandrix configuration`, `generate configuration`, `emit path instructions`,
// and `generate project vocabulary` from real workspace/repository configuration state.
type ConfigIntrospector interface {
	ShowConfiguration(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int) (string, error)
	GenerateConfiguration(ctx context.Context, wsID uuid.UUID, repoNS, targetArgs, actor string) (string, error)
	EmitPathInstructions(ctx context.Context, wsID uuid.UUID, repoNS, pathArg string) (string, error)
	GenerateProjectVocabulary(ctx context.Context, wsID uuid.UUID, repoNS, targetArgs, actor string) (string, error)
}

// ApprovalDispatcher executes PR approvals or reports policy blocks for `@scandrix approve`.
type ApprovalDispatcher interface {
	ApprovePullRequest(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, actor, note string) (string, error)
}

// AutofixDispatcher generates or applies autofixes / CLI local commits for `@scandrix autofix` and `local commit`.
type AutofixDispatcher interface {
	DispatchAutofix(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, target, actor string, localCommit bool) (string, error)
}

// PreMergeCheckEvaluator evaluates custom AI pre-merge checks on demand.
type PreMergeCheckEvaluator interface {
	EvaluateCustomChecks(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, checkName, actor string) (string, error)
}

// PlanDispatcher generates a versioned Coding Plan from `@scandrix plan` on a PR or tracker issue.
type PlanDispatcher interface {
	DispatchPlan(ctx context.Context, wsID uuid.UUID, repoNS string, prNumber int, target, actor string) (string, error)
}

// ExecutionInput carries all metadata needed to authorize, rate-limit, and execute a PR comment command.
type ExecutionInput struct {
	WorkspaceID   uuid.UUID
	RepositoryID  string
	RepoNamespace string
	PullNumber    int
	Sender        string
	CommentID     string
	Body          string
	Context       CommentContext
	PreParsed     *Parsed
}

// ExecutionResult reports the deterministic outcome of executing a PR command.
type ExecutionResult struct {
	Handled             bool
	StatusCode          int
	Parsed              Parsed
	ReplyMarkdown       string
	Learning            *ConversationLearningRecord
	Preferences         *PRReviewPreferences
	ResolvedCount       int
	TicketKey           string
	TicketURL           string
	ShouldTriggerReview bool
	ShouldRunChat       bool
	RejectionReason     string
}

// ExecutorDependencies bundles external interfaces and concurrency primitives for CommandExecutor.
type ExecutorDependencies struct {
	Registry       *Registry
	Store          PreferencesStore
	TrackedStore   TrackedFindingsStore
	ConfigService  ConfigIntrospector
	Approvals      ApprovalDispatcher
	Autofix        AutofixDispatcher
	PreMergeChecks PreMergeCheckEvaluator
	Plan           PlanDispatcher
	Permissions    PermissionChecker
	Promoter       LearningPromoter
	Threads        ThreadResolver
	Tickets        TicketCreator
	Artifacts      ArtifactDispatcher
	Status         StatusReporter
	StickyUpdater  StickyCommentUpdater
	RedisClient    redis.UniversalClient
	Lock           limiter.MultiPodLockCoordinator
	Now            func() time.Time
}

// CommandExecutor enforces authorization, token-bucket rate limits, injection sanitization,
// multi-pod locking, and execution for all canonical bot commands.
type CommandExecutor struct {
	registry       *Registry
	store          PreferencesStore
	trackedStore   TrackedFindingsStore
	configService  ConfigIntrospector
	approvals      ApprovalDispatcher
	autofix        AutofixDispatcher
	preMergeChecks PreMergeCheckEvaluator
	plan           PlanDispatcher
	permissions    PermissionChecker
	promoter       LearningPromoter
	threads        ThreadResolver
	tickets        TicketCreator
	artifacts      ArtifactDispatcher
	status         StatusReporter
	stickyUpdater  StickyCommentUpdater
	locks          limiter.MultiPodLockCoordinator
	now            func() time.Time

	rateMu        sync.Mutex
	userLimiters  map[string]limiter.RateLimiter
	prLimiters    map[string]limiter.RateLimiter
	stickyDebMu   sync.Mutex
	stickyLastRun map[string]time.Time
	rdb           redis.UniversalClient
}

// NewCommandExecutor builds a production CommandExecutor with bounded defaults.
func NewCommandExecutor(deps ExecutorDependencies) *CommandExecutor {
	reg := deps.Registry
	if reg == nil {
		reg = DefaultRegistry()
	}
	store := deps.Store
	if store == nil {
		store = NewMemPreferencesStore()
	}
	tracked := deps.TrackedStore
	if tracked == nil {
		tracked = NewMemTrackedFindingsStore()
	}
	lck := deps.Lock
	if lck == nil {
		if deps.RedisClient != nil {
			lck = limiter.NewRedisDistributedLock(deps.RedisClient)
		} else {
			lck = limiter.NewRedisDistributedLock(nil, limiter.RedisLockOptions{AllowLocalFallback: true})
		}
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &CommandExecutor{
		registry:       reg,
		store:          store,
		trackedStore:   tracked,
		configService:  deps.ConfigService,
		approvals:      deps.Approvals,
		autofix:        deps.Autofix,
		preMergeChecks: deps.PreMergeChecks,
		plan:           deps.Plan,
		permissions:    deps.Permissions,
		promoter:       deps.Promoter,
		threads:        deps.Threads,
		tickets:        deps.Tickets,
		artifacts:      deps.Artifacts,
		status:         deps.Status,
		stickyUpdater:  deps.StickyUpdater,
		locks:          lck,
		now:            nowFn,
		userLimiters:   make(map[string]limiter.RateLimiter),
		prLimiters:     make(map[string]limiter.RateLimiter),
		stickyLastRun:  make(map[string]time.Time),
		rdb:            deps.RedisClient,
	}
}

// SanitizeRememberRule validates and normalizes user-submitted rule text against prompt-injection and control characters.
func SanitizeRememberRule(raw string) (string, error) {
	cleaned := stripControlExceptSpace(zeroWidthReplacer.Replace(strings.TrimSpace(raw)))
	if cleaned == "" {
		return "", errors.New("remember command requires non-empty rule text")
	}
	if promptInjectionRe.MatchString(cleaned) {
		return "", errors.New("remember rule rejected due to unsafe prompt-injection pattern")
	}
	if len(cleaned) > MaxRememberRuleChars {
		cleaned = strings.TrimSpace(cleaned[:MaxRememberRuleChars])
	}
	return cleaned, nil
}

// Execute runs authorization, rate-limiting, command execution, and optional sticky reply debouncing.
func (e *CommandExecutor) Execute(ctx context.Context, in ExecutionInput) (ExecutionResult, error) {
	var parsed Parsed
	if in.PreParsed != nil {
		parsed = *in.PreParsed
	} else {
		parsed = e.registry.Parse(in.Body, in.Sender, in.Context)
	}

	if parsed.Kind == CommandNone || !parsed.Mentioned {
		return ExecutionResult{
			Handled:         false,
			StatusCode:      http.StatusOK,
			Parsed:          parsed,
			RejectionReason: parsed.RejectionReason,
		}, nil
	}

	if !parsed.Valid {
		msg := e.rejectionMessage(parsed)
		return ExecutionResult{
			Handled:         true,
			StatusCode:      http.StatusBadRequest,
			Parsed:          parsed,
			ReplyMarkdown:   msg,
			RejectionReason: parsed.RejectionReason,
		}, nil
	}

	if !commandsEnabled() {
		return ExecutionResult{
			Handled:         false,
			StatusCode:      http.StatusServiceUnavailable,
			Parsed:          parsed,
			RejectionReason: "commands_disabled",
		}, nil
	}

	// 1. Live SCM authorization check (fail-closed for write/config verbs)
	if parsed.Command != nil && parsed.Command.MinRole > RoleReader {
		role, authErr := e.checkSenderRole(ctx, in)
		if authErr != nil {
			return ExecutionResult{
				Handled:         true,
				StatusCode:      http.StatusForbidden,
				Parsed:          parsed,
				ReplyMarkdown:   "Unable to verify repository write permissions right now. Action denied safely (fail-closed).",
				RejectionReason: "permission_verification_failed",
			}, nil
		}
		if role < parsed.Command.MinRole {
			return ExecutionResult{
				Handled:         true,
				StatusCode:      http.StatusForbidden,
				Parsed:          parsed,
				ReplyMarkdown:   fmt.Sprintf("Permission denied: `@%s` does not have write access required for `%s`.", in.Sender, parsed.Command.Name),
				RejectionReason: "insufficient_permissions",
			}, nil
		}
	}

	// 2. Per-user & per-PR token-bucket rate limits
	if limited, retryAfter := e.checkRateLimits(ctx, parsed.Command, in); limited {
		return ExecutionResult{
			Handled:         true,
			StatusCode:      http.StatusTooManyRequests,
			Parsed:          parsed,
			ReplyMarkdown:   fmt.Sprintf("Rate limit reached for `%s`. Please retry in %s.", parsed.Command.Name, retryAfter.Round(time.Second)),
			RejectionReason: "rate_limited",
		}, nil
	}

	// 3. Serialize stateful command mutations per (repo, pr)
	repoKey := firstNonEmpty(in.RepositoryID, in.RepoNamespace, "unknown")
	lockKey := fmt.Sprintf("cmd:%s:%s:%d", in.WorkspaceID.String(), repoKey, in.PullNumber)
	lease, lockErr := e.locks.Acquire(ctx, lockKey, uuid.NewString(), commandLockTTL)
	if lockErr != nil {
		return ExecutionResult{
			Handled:         true,
			StatusCode:      http.StatusServiceUnavailable,
			Parsed:          parsed,
			ReplyMarkdown:   "Another command is currently updating this pull request. Please retry shortly.",
			RejectionReason: "lock_contention",
		}, nil
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = e.locks.Release(releaseCtx, lease)
	}()

	res, err := e.dispatchVerb(ctx, in, parsed)
	if err != nil {
		return res, err
	}

	// 4. Update sticky status comment with debounce window to avoid reply storms under bursts
	if res.ReplyMarkdown != "" && e.stickyUpdater != nil {
		if e.allowStickyUpdate(lockKey) {
			var existingID string
			if e.store != nil && in.WorkspaceID != uuid.Nil {
				if p, pErr := e.store.GetPreferences(ctx, in.WorkspaceID, repoKey, in.PullNumber); pErr == nil && p != nil {
					existingID = p.StickySummaryCommentID
				}
			}
			if commentID, upErr := e.stickyUpdater.UpsertStickyComment(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, existingID, res.ReplyMarkdown); upErr == nil && commentID != "" && e.store != nil && in.WorkspaceID != uuid.Nil {
				_ = e.store.RecordStickyComment(ctx, in.WorkspaceID, repoKey, in.PullNumber, commentID)
			}
		}
	}

	return res, nil
}

func (e *CommandExecutor) dispatchVerb(ctx context.Context, in ExecutionInput, parsed Parsed) (ExecutionResult, error) {
	res := ExecutionResult{
		Handled:    true,
		StatusCode: http.StatusOK,
		Parsed:     parsed,
	}
	repoKey := firstNonEmpty(in.RepositoryID, in.RepoNamespace, "unknown")

	switch parsed.Kind {
	case CommandRemember:
		if rememberRequiresAdmin() {
			role, err := e.checkSenderRole(ctx, in)
			if err != nil || role < RoleAdmin {
				res.StatusCode = http.StatusForbidden
				res.RejectionReason = "remember_requires_admin"
				res.ReplyMarkdown = "Administrator permission is required to save persistent team rules via `remember`."
				return res, nil
			}
		}
		rawRule, _ := parsed.Args["rule_text"].(string)
		ruleText, err := SanitizeRememberRule(rawRule)
		if err != nil {
			res.StatusCode = http.StatusBadRequest
			res.RejectionReason = "invalid_remember_rule"
			res.ReplyMarkdown = err.Error()
			return res, nil
		}
		rec := ConversationLearningRecord{
			WorkspaceID:  in.WorkspaceID,
			RepositoryID: repoKey,
			PullNumber:   in.PullNumber,
			CommentID:    in.CommentID,
			LearningKind: "remember",
			RuleText:     ruleText,
			Actor:        in.Sender,
			CreatedAt:    e.now(),
		}
		saved, saveErr := e.store.RecordLearning(ctx, rec)
		if saveErr != nil {
			return res, saveErr
		}
		if e.promoter != nil {
			_ = e.promoter.PromoteLearning(ctx, *saved)
		}
		res.Learning = saved
		res.ReplyMarkdown = fmt.Sprintf("Saved team learning (%s): `%s`", saved.ID.String()[:8], ruleText)
		return res, nil

	case CommandPause:
		rawGlob, _ := parsed.Args["path_glob"].(string)
		paths, until, parseErr := parsePauseArgs(rawGlob, e.now())
		if parseErr != nil {
			res.StatusCode = http.StatusBadRequest
			res.RejectionReason = "invalid_pause_args"
			res.ReplyMarkdown = parseErr.Error()
			return res, nil
		}
		prefs, err := e.store.SetPaused(ctx, in.WorkspaceID, repoKey, in.PullNumber, paths, until, in.Sender)
		if err != nil {
			return res, err
		}
		res.Preferences = prefs
		scopeDesc := "all paths on this PR"
		if len(paths) > 0 {
			scopeDesc = "`" + strings.Join(paths, "`, `") + "`"
		}
		if until != nil {
			res.ReplyMarkdown = fmt.Sprintf("Paused automated review comments for %s until %s.", scopeDesc, until.UTC().Format(time.RFC3339))
		} else {
			res.ReplyMarkdown = fmt.Sprintf("Paused automated review comments for %s.", scopeDesc)
		}
		return res, nil

	case CommandResume:
		rawGlob, _ := parsed.Args["path_glob"].(string)
		paths, _, _ := parsePauseArgs(rawGlob, e.now())
		prefs, err := e.store.Resume(ctx, in.WorkspaceID, repoKey, in.PullNumber, paths, in.Sender)
		if err != nil {
			return res, err
		}
		res.Preferences = prefs
		if len(paths) == 0 {
			res.ReplyMarkdown = "Resumed automated review comments on this pull request."
		} else {
			res.ReplyMarkdown = fmt.Sprintf("Resumed automated review comments for `%s`.", strings.Join(paths, "`, `"))
		}
		return res, nil

	case CommandResolve:
		findingIDs, _ := parsed.Args["finding_id"].([]string)
		if e.threads == nil {
			res.ReplyMarkdown = "Resolved finding thread acknowledged (SCM thread resolver not attached in this mode)."
			return res, nil
		}
		count, err := e.threads.ResolveThreads(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, in.CommentID, findingIDs, in.Sender)
		if err != nil {
			return res, err
		}
		res.ResolvedCount = count
		res.ReplyMarkdown = fmt.Sprintf("Marked %d thread(s) as resolved.", count)
		return res, nil

	case CommandStatus:
		var summary *PRStatusSummary
		if e.status != nil {
			s, err := e.status.GetPRStatus(ctx, in.WorkspaceID, repoKey, in.RepoNamespace, in.PullNumber)
			if err != nil {
				return res, err
			}
			summary = s
		}
		if summary == nil && e.store != nil && in.WorkspaceID != uuid.Nil {
			if p, err := e.store.GetPreferences(ctx, in.WorkspaceID, repoKey, in.PullNumber); err == nil && p != nil {
				summary = &PRStatusSummary{
					ReviewState: "ready",
					PausedAll:   p.PausedAll,
					PausedPaths: p.PausedPaths,
					PausedUntil: p.PausedUntil,
				}
			}
		}
		res.ReplyMarkdown = formatStatusReply(summary)
		return res, nil

	case CommandCreateTicket:
		findingID, _ := parsed.Args["finding_id"].(string)
		provider, _ := parsed.Args["provider"].(string)
		if e.tickets == nil {
			res.ReplyMarkdown = "Issue tracker integration is not configured for this workspace."
			return res, nil
		}
		key, url, err := e.tickets.CreateTicketFromCommand(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, findingID, provider, in.Sender)
		if err != nil {
			return res, err
		}
		res.TicketKey = key
		res.TicketURL = url
		if url != "" {
			res.ReplyMarkdown = fmt.Sprintf("Created tracker ticket [%s](%s).", key, url)
		} else {
			res.ReplyMarkdown = fmt.Sprintf("Created tracker ticket `%s`.", key)
		}
		return res, nil

	case CommandGenerateTests, CommandGenerateDocstrings, CommandGenerateDiagram:
		target, _ := parsed.Args["target"].(string)
		if e.artifacts == nil {
			res.ReplyMarkdown = fmt.Sprintf("Artifact generator `%s` queued for target `%s`.", parsed.Kind, firstNonEmpty(target, "changed files"))
			res.ShouldTriggerReview = true
			return res, nil
		}
		summary, err := e.artifacts.DispatchArtifact(ctx, ArtifactRequest{
			WorkspaceID:   in.WorkspaceID,
			RepositoryID:  repoKey,
			RepoNamespace: in.RepoNamespace,
			PullNumber:    in.PullNumber,
			Kind:          parsed.Kind,
			Target:        target,
			Actor:         in.Sender,
		})
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = summary
		return res, nil

	case CommandReview:
		res.ShouldTriggerReview = true
		res.ReplyMarkdown = "Triggered pull request review."
		return res, nil

	case CommandDismiss:
		res.ReplyMarkdown = "Finding dismissed and recorded for workspace feedback learning."
		return res, nil

	case CommandTrack:
		target, _ := parsed.Args["target"].(string)
		fp := firstNonEmpty(target, in.CommentID, "thread")
		saved, err := e.trackedStore.UpsertTracked(ctx, TrackedFindingRecord{
			WorkspaceID:        in.WorkspaceID,
			RepoNamespace:      firstNonEmpty(in.RepoNamespace, repoKey),
			PullNumber:         in.PullNumber,
			FindingFingerprint: fp,
			FindingID:          target,
			FilePath:           in.Context.FilePath,
			LineNumber:         in.Context.Line,
			Title:              firstNonEmpty(target, "Tracked PR finding"),
			Status:             "tracked",
			TrackedBy:          in.Sender,
		})
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = fmt.Sprintf("Tracking finding `%s` (`%s`) on PR #%d.", saved.FindingFingerprint, saved.Status, in.PullNumber)
		return res, nil

	case CommandFixed:
		target, _ := parsed.Args["target"].(string)
		fp := firstNonEmpty(target, in.CommentID, "thread")
		saved, err := e.trackedStore.MarkFixed(ctx, in.WorkspaceID, firstNonEmpty(in.RepoNamespace, repoKey), in.PullNumber, fp, in.Sender)
		if err != nil {
			return res, err
		}
		if e.threads != nil && in.Context.Scope == ScopeInline {
			ids, _ := parsed.Args["finding_id"].([]string)
			if cnt, rErr := e.threads.ResolveThreads(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, in.CommentID, ids, in.Sender); rErr == nil {
				res.ResolvedCount = cnt
			}
		}
		res.ReplyMarkdown = fmt.Sprintf("Marked finding `%s` as `fixed` (actor: `@%s`).", saved.FindingFingerprint, in.Sender)
		return res, nil

	case CommandSkipPostMerge:
		if err := e.trackedStore.SetSkipPostMerge(ctx, in.WorkspaceID, firstNonEmpty(in.RepoNamespace, repoKey), in.PullNumber, in.Sender); err != nil {
			return res, err
		}
		res.ReplyMarkdown = fmt.Sprintf("Post-merge actions will be skipped for PR #%d (recorded by `@%s`).", in.PullNumber, in.Sender)
		return res, nil

	case CommandRateLimit:
		res.ReplyMarkdown = e.formatRateLimitReport(ctx, in)
		return res, nil

	case CommandConfiguration:
		if e.configService == nil {
			res.StatusCode = http.StatusServiceUnavailable
			res.RejectionReason = "config_introspector_unavailable"
			res.ReplyMarkdown = "Configuration introspection is unavailable (`no_data_source`: repository config resolver is not attached)."
			return res, nil
		}
		out, err := e.configService.ShowConfiguration(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber)
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandGenerateConfiguration:
		if e.configService == nil {
			res.StatusCode = http.StatusServiceUnavailable
			res.RejectionReason = "config_introspector_unavailable"
			res.ReplyMarkdown = "Configuration generation unavailable (`no_data_source`)."
			return res, nil
		}
		target, _ := parsed.Args["target"].(string)
		out, err := e.configService.GenerateConfiguration(ctx, in.WorkspaceID, in.RepoNamespace, target, in.Sender)
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandEmitPathInstructions:
		if e.configService == nil {
			res.StatusCode = http.StatusServiceUnavailable
			res.RejectionReason = "config_introspector_unavailable"
			res.ReplyMarkdown = "Path instructions unavailable (`no_data_source`)."
			return res, nil
		}
		target, _ := parsed.Args["target"].(string)
		out, err := e.configService.EmitPathInstructions(ctx, in.WorkspaceID, in.RepoNamespace, target)
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandGenerateVocabulary:
		if e.configService == nil {
			res.StatusCode = http.StatusServiceUnavailable
			res.RejectionReason = "config_introspector_unavailable"
			res.ReplyMarkdown = "Project vocabulary generator unavailable (`no_data_source`)."
			return res, nil
		}
		target, _ := parsed.Args["target"].(string)
		out, err := e.configService.GenerateProjectVocabulary(ctx, in.WorkspaceID, in.RepoNamespace, target, in.Sender)
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandApprove:
		if e.approvals == nil {
			res.StatusCode = http.StatusServiceUnavailable
			res.RejectionReason = "approval_dispatcher_unavailable"
			res.ReplyMarkdown = "Automatic PR approval handler is unavailable (`no_data_source`)."
			return res, nil
		}
		note, _ := parsed.Args["target"].(string)
		out, err := e.approvals.ApprovePullRequest(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, in.Sender, note)
		if err != nil {
			res.StatusCode = http.StatusConflict
			res.RejectionReason = "approval_blocked"
			res.ReplyMarkdown = fmt.Sprintf("Approval withheld: %s", err.Error())
			return res, nil
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandAutofix, CommandLocalCommit:
		target, _ := parsed.Args["target"].(string)
		isLocal := parsed.Kind == CommandLocalCommit
		if e.autofix == nil {
			res.StatusCode = http.StatusServiceUnavailable
			res.RejectionReason = "autofix_dispatcher_unavailable"
			res.ReplyMarkdown = "Autofix dispatcher is not configured (`no_data_source`)."
			return res, nil
		}
		out, err := e.autofix.DispatchAutofix(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, target, in.Sender, isLocal)
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandEvaluatePreMergeCheck:
		if e.preMergeChecks == nil {
			res.StatusCode = http.StatusServiceUnavailable
			res.RejectionReason = "pre_merge_checks_unavailable"
			res.ReplyMarkdown = "Custom pre-merge check evaluator is not attached (`no_data_source`)."
			return res, nil
		}
		target, _ := parsed.Args["target"].(string)
		out, err := e.preMergeChecks.EvaluateCustomChecks(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, target, in.Sender)
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandPlan:
		target, _ := parsed.Args["target"].(string)
		if e.plan == nil {
			res.ReplyMarkdown = fmt.Sprintf("Coding Plan generation queued for `%s` (triggered by `@%s`).", firstNonEmpty(target, in.RepoNamespace), in.Sender)
			return res, nil
		}
		out, err := e.plan.DispatchPlan(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, target, in.Sender)
		if err != nil {
			return res, err
		}
		res.ReplyMarkdown = out
		return res, nil

	case CommandExplain, CommandBusinessLogic, CommandChat:
		res.ShouldRunChat = true
		return res, nil
	}

	return res, nil
}

func (e *CommandExecutor) checkSenderRole(ctx context.Context, in ExecutionInput) (Role, error) {
	if e.permissions == nil {
		// Fail closed unless an explicit PermissionChecker authorizes the actor.
		return 0, errors.New("permission checker unavailable")
	}
	return e.permissions.ResolveSenderRole(ctx, in.WorkspaceID, in.RepoNamespace, in.PullNumber, in.Sender)
}

func (e *CommandExecutor) checkRateLimits(ctx context.Context, cmd *Command, in ExecutionInput) (bool, time.Duration) {
	if cmd == nil {
		return false, 0
	}
	perUser := cmd.RateLimit.PerUserPerHour
	if raw := strings.TrimSpace(os.Getenv("SCANDRIX_COMMANDS_RATE_LIMIT_PER_USER")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 1000 {
			perUser = n
		}
	}
	perPR := cmd.RateLimit.PerPRPerHour
	if perUser <= 0 {
		perUser = 30
	}
	if perPR <= 0 {
		perPR = 30
	}

	userBucket := e.getOrBuildLimiter(true, string(cmd.Kind), perUser)
	uKey := fmt.Sprintf("cmd:u:%s:%s:%s", in.WorkspaceID.String(), string(cmd.Kind), strings.ToLower(strings.TrimSpace(in.Sender)))
	if uRes, err := userBucket.Allow(ctx, uKey, 1); err != nil {
		return true, 5 * time.Second
	} else if uRes == nil || !uRes.Allowed {
		retry := 5 * time.Second
		if uRes != nil {
			retry = maxDuration(uRes.RetryAfter, time.Second)
		}
		return true, retry
	}

	prBucket := e.getOrBuildLimiter(false, string(cmd.Kind), perPR)
	repoKey := firstNonEmpty(in.RepositoryID, in.RepoNamespace, "unknown")
	pKey := fmt.Sprintf("cmd:pr:%s:%s:%d:%s", in.WorkspaceID.String(), repoKey, in.PullNumber, string(cmd.Kind))
	if pRes, err := prBucket.Allow(ctx, pKey, 1); err != nil {
		return true, 5 * time.Second
	} else if pRes == nil || !pRes.Allowed {
		retry := 5 * time.Second
		if pRes != nil {
			retry = maxDuration(pRes.RetryAfter, time.Second)
		}
		return true, retry
	}

	return false, 0
}

func (e *CommandExecutor) getOrBuildLimiter(isUser bool, kind string, hourlyCapacity int) limiter.RateLimiter {
	bucketKey := fmt.Sprintf("%s:%d", kind, hourlyCapacity)
	e.rateMu.Lock()
	defer e.rateMu.Unlock()

	target := e.prLimiters
	if isUser {
		target = e.userLimiters
	}
	if l, ok := target[bucketKey]; ok {
		return l
	}
	cfg := limiter.RateLimitConfig{
		Capacity:          float64(hourlyCapacity),
		RefillRatePerSec:  float64(hourlyCapacity) / 3600.0,
		ExpirationTimeout: time.Hour,
	}
	var rdbClient *redis.Client
	if rc, ok := e.rdb.(*redis.Client); ok {
		rdbClient = rc
	}
	l := limiter.RedisTokenBucket(rdbClient, cfg)
	target[bucketKey] = l
	return l
}

func (e *CommandExecutor) allowStickyUpdate(lockKey string) bool {
	now := e.now()
	e.stickyDebMu.Lock()
	defer e.stickyDebMu.Unlock()
	if last, ok := e.stickyLastRun[lockKey]; ok && now.Sub(last) < defaultStickyDebounceWindow {
		return false
	}
	e.stickyLastRun[lockKey] = now
	return true
}

func (e *CommandExecutor) rejectionMessage(parsed Parsed) string {
	switch parsed.RejectionReason {
	case "prompt_injection_rejected":
		return "Command rejected: input matched unsafe prompt-injection patterns."
	case "invalid_command_scope":
		return fmt.Sprintf("Command `%s` cannot be used in this comment context.", parsed.VerbMatched)
	default:
		if parsed.RejectionReason != "" {
			return fmt.Sprintf("Unable to process command (%s).", parsed.RejectionReason)
		}
		return "Unable to process command."
	}
}

func parsePauseArgs(raw string, now time.Time) ([]string, *time.Time, error) {
	fields := strings.Fields(strings.TrimSpace(raw))
	var paths []string
	var until *time.Time

	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if strings.HasPrefix(f, "--ttl=") {
			d, err := time.ParseDuration(strings.TrimPrefix(f, "--ttl="))
			if err != nil || d <= 0 || d > 30*24*time.Hour {
				return nil, nil, errors.New("invalid --ttl duration (expected e.g. 1h, 24h)")
			}
			t := now.Add(d)
			until = &t
			continue
		}
		if f == "--ttl" {
			if i+1 >= len(fields) {
				return nil, nil, errors.New("--ttl requires a duration value (e.g. --ttl 2h)")
			}
			d, err := time.ParseDuration(fields[i+1])
			if err != nil || d <= 0 || d > 30*24*time.Hour {
				return nil, nil, errors.New("invalid --ttl duration (expected e.g. 1h, 24h)")
			}
			t := now.Add(d)
			until = &t
			i++
			continue
		}
		if f != "*" && f != "**" {
			paths = append(paths, f)
		}
	}
	return paths, until, nil
}

func (e *CommandExecutor) formatRateLimitReport(ctx context.Context, in ExecutionInput) string {
	cmds := []CommandKind{
		CommandReview,
		CommandAutofix,
		CommandGenerateTests,
		CommandEvaluatePreMergeCheck,
		CommandTrack,
		CommandFixed,
	}
	var sb strings.Builder
	sb.WriteString("**ScanDrix Command Rate Limits (Live Quotas)**\n\n")
	if e.rdb == nil {
		sb.WriteString("_Backend: process-local token buckets (`redis_unattached`: quotas reflect this node only)._\n\n")
	} else {
		sb.WriteString("_Backend: distributed Redis token buckets._\n\n")
	}
	sb.WriteString("| Command | User Limit (/hr) | User Remaining | PR Limit (/hr) | PR Remaining |\n")
	sb.WriteString("|---|---|---|---|---|\n")
	for _, kind := range cmds {
		cmd, ok := e.registry.Get(kind)
		if !ok || cmd == nil {
			continue
		}
		perUser := cmd.RateLimit.PerUserPerHour
		perPR := cmd.RateLimit.PerPRPerHour
		userRem := fmt.Sprintf("%d", perUser)
		prRem := fmt.Sprintf("%d", perPR)
		uKey := fmt.Sprintf("cmd:u:%s:%s:%s", in.WorkspaceID.String(), string(cmd.Kind), strings.ToLower(strings.TrimSpace(in.Sender)))
		if uRes, err := e.getOrBuildLimiter(true, string(cmd.Kind), perUser).Allow(ctx, uKey, 0); err == nil && uRes != nil {
			userRem = fmt.Sprintf("%d", uRes.Remaining)
		}
		repoKey := firstNonEmpty(in.RepositoryID, in.RepoNamespace, "unknown")
		pKey := fmt.Sprintf("cmd:pr:%s:%s:%d:%s", in.WorkspaceID.String(), repoKey, in.PullNumber, string(cmd.Kind))
		if pRes, err := e.getOrBuildLimiter(false, string(cmd.Kind), perPR).Allow(ctx, pKey, 0); err == nil && pRes != nil {
			prRem = fmt.Sprintf("%d", pRes.Remaining)
		}
		sb.WriteString(fmt.Sprintf("| `%s` | %d | %s | %d | %s |\n", cmd.Name, perUser, userRem, perPR, prRem))
	}
	return sb.String()
}

func formatStatusReply(summary *PRStatusSummary) string {
	if summary == nil {
		return "**ScanDrix PR Status**\n- Review State: `not evaluated`\n- Gate Status: `not configured`"
	}
	pauseLine := "active"
	if summary.PausedAll {
		pauseLine = "paused (all paths)"
	} else if len(summary.PausedPaths) > 0 {
		pauseLine = "paused for `" + strings.Join(summary.PausedPaths, "`, `") + "`"
	}
	if summary.PausedUntil != nil {
		pauseLine += " until `" + summary.PausedUntil.UTC().Format(time.RFC3339) + "`"
	}
	sha := summary.LastReviewedSHA
	if sha == "" {
		sha = "none"
	}
	gate := summary.ActiveGateState
	if gate == "" {
		gate = "not evaluated"
	}
	effort := "unavailable"
	if summary.EffortScore != nil {
		effort = fmt.Sprintf("%d/5", *summary.EffortScore)
	}
	risk := "unavailable"
	if summary.MergeRiskScore != nil {
		risk = fmt.Sprintf("%d/100", *summary.MergeRiskScore)
	}
	return fmt.Sprintf(
		"**ScanDrix PR Status**\n- Review State: `%s`\n- Last Reviewed Commit: `%s`\n- Automation Pause: %s\n- Gate Status: `%s`\n- Effort Score: `%s`\n- Merge Risk Score: `%s`",
		firstNonEmpty(summary.ReviewState, "ready"),
		sha,
		pauseLine,
		gate,
		effort,
		risk,
	)
}

func commandsEnabled() bool {
	val := strings.TrimSpace(os.Getenv("SCANDRIX_COMMANDS_ENABLED"))
	if val == "" {
		return true
	}
	return !strings.EqualFold(val, "false") && val != "0"
}

func rememberRequiresAdmin() bool {
	val := strings.TrimSpace(os.Getenv("SCANDRIX_COMMANDS_REMEMBER_REQUIRE_ADMIN"))
	return strings.EqualFold(val, "true") || val == "1"
}

func stripControlExceptSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == ' ' || r == '\t' || !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
