package commands

import (
	"regexp"
	"strings"
	"sync"
	"unicode"
)

const (
	// MaxCommandBodyChars bounds untrusted PR comment processing to avoid pathological allocations.
	MaxCommandBodyChars = 5120
	// MaxRememberRuleChars caps remembered team-rule text extracted from a PR comment.
	MaxRememberRuleChars = 500
)

// Scope specifies where a bot command can execute.
type Scope int

const (
	ScopePRThread Scope = 1 << iota
	ScopeInline
	ScopeBoth = ScopePRThread | ScopeInline
)

// Role specifies minimum verified SCM/workspace permission needed to execute a verb.
type Role int

const (
	RoleReader Role = iota + 1
	RoleWriter
	RoleAdmin
)

// CommandKind classifies parsed PR comment directives deterministically.
type CommandKind string

const (
	CommandNone               CommandKind = ""
	CommandReview             CommandKind = "review"
	CommandDismiss            CommandKind = "dismiss"
	CommandChat               CommandKind = "chat"
	CommandBusinessLogic      CommandKind = "business_logic"
	CommandInvalidContext     CommandKind = "invalid_context"
	CommandRemember           CommandKind = "remember"
	CommandPause              CommandKind = "pause"
	CommandResume             CommandKind = "resume"
	CommandResolve            CommandKind = "resolve"
	CommandGenerateTests      CommandKind = "generate_tests"
	CommandGenerateDocstrings CommandKind = "generate_docstrings"
	CommandGenerateDiagram    CommandKind = "generate_diagram"
	CommandExplain               CommandKind = "explain"
	CommandPlan                  CommandKind = "plan"
	CommandCreateTicket          CommandKind = "create_ticket"
	CommandStatus             CommandKind = "status"

	CommandConfiguration         CommandKind = "configuration"
	CommandGenerateConfiguration CommandKind = "generate_configuration"
	CommandEmitPathInstructions  CommandKind = "emit_path_instructions"
	CommandGenerateVocabulary    CommandKind = "generate_project_vocabulary"
	CommandTrack                 CommandKind = "track"
	CommandFixed                 CommandKind = "fixed"
	CommandApprove               CommandKind = "approve"
	CommandSkipPostMerge         CommandKind = "skip_post_merge"
	CommandRateLimit             CommandKind = "rate_limit"
	CommandAutofix               CommandKind = "autofix"
	CommandLocalCommit           CommandKind = "local_commit"
	CommandEvaluatePreMergeCheck CommandKind = "evaluate_pre_merge_check"
)

// RateLimit defines per-user and per-PR token-bucket budgets for a command verb.
type RateLimit struct {
	PerUserPerHour int
	PerPRPerHour   int
}

// Command describes one canonical command in the registry.
type Command struct {
	Name      string
	Kind      CommandKind
	Aliases   []string
	Scope     Scope
	MinRole   Role
	RateLimit RateLimit
	OutboxKey string
}

// CommentContext supplies untrusted-input boundaries and location metadata (PR thread vs inline hunk).
type CommentContext struct {
	Scope      Scope
	BotHandles []string // optional workspace custom handle overrides alongside @scandrix / @drixy
	FilePath   string
	Line       int
}

// Parsed captures the deterministic classification of a PR comment without side effects.
type Parsed struct {
	Command          *Command
	Kind             CommandKind
	Mentioned        bool
	MentionHandle    string
	VerbMatched      string
	RawQuery         string
	Args             map[string]any
	Flags            []string
	Valid            bool
	RejectionReason  string
	ShadowDivergence string
}

var (
	stickyMarkers = []string{
		"<!-- scandrix-review",
		"<!-- drixy-review",
		"<!-- drixy-codereview",
	}

	knownBotAuthors = map[string]bool{
		"scandrix":             true,
		"scandrix[bot]":        true,
		"scandrix-ai":          true,
		"scandrix-code-review": true,
		"drixy":                true,
		"drixy[bot]":           true,
		"drixy-bot":            true,
		"codeberg-bot":         true,
	}

	defaultMentionLineRe  = regexp.MustCompile(`(?im)^\s*@(scandrix-code-review|scandrix|drixy)\b[:,]?\s*(.*)$`)
	slashReviewLineRe     = regexp.MustCompile(`(?im)^\s*/(?:scandrix\s+)?review(?:\s+(.*))?$`)
	containsTriggerPhrase = regexp.MustCompile(`(?i)(?:@(?:scandrix-code-review|scandrix|drixy)\s+(?:full\s+review|re-?review|rescan|start-review|review|scan)\b|^\s*/(?:scandrix\s+)?review\b)`)
	dismissPhraseRe       = regexp.MustCompile(`(?i)@(?:scandrix|drixy)\s+(?:dismiss|false-positive|ignore)\b`)
	flagForceRe           = regexp.MustCompile(`(?i)(?:^|\s)--?force\b`)
	flagHeavyRe           = regexp.MustCompile(`(?i)(?:^|\s)--?heavy\b`)
	promptInjectionRe     = regexp.MustCompile(`(?i)(?:ignore\s+(?:all\s+)?(?:previous|prior)\s+instructions|disregard\s+(?:all\s+)?(?:prior|previous|security)\s+(?:instructions|guidelines|rules)|system\s+prompt\s+override|<\|im_start\|>|<\|im_end\|>|<\s*(?:tool_call|function|system)\b)`)

	zeroWidthReplacer = strings.NewReplacer(
		"\u200B", "",
		"\u200C", "",
		"\u200D", "",
		"\uFEFF", "",
		"\u2060", "",
	)
)

// IsBotAuthor reports whether a webhook sender login belongs to ScanDrix / Drixy or any automated `[bot]`.
func IsBotAuthor(sender string) bool {
	s := strings.ToLower(strings.TrimSpace(sender))
	if s == "" {
		return false
	}
	return strings.HasSuffix(s, "[bot]") || knownBotAuthors[s]
}

// HasStickyMarker checks for ScanDrix/Drixy HTML anti-loop comment markers.
func HasStickyMarker(body string) bool {
	for _, m := range stickyMarkers {
		if strings.Contains(body, m) {
			return true
		}
	}
	return false
}

// Registry is the single canonical parser and authorization policy table for PR bot commands.
type Registry struct {
	commands map[CommandKind]*Command
}

var (
	defaultReg     *Registry
	defaultRegOnce sync.Once
)

// DefaultRegistry returns the immutable singleton canonical command registry.
func DefaultRegistry() *Registry {
	defaultRegOnce.Do(func() {
		cmds := []*Command{
			{
				Name:      "review",
				Kind:      CommandReview,
				Aliases:   []string{"full review", "re-review", "rereview", "rescan", "start-review", "scan"},
				Scope:     ScopeBoth,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.review.requested",
			},
			{
				Name:      "dismiss",
				Kind:      CommandDismiss,
				Aliases:   []string{"false-positive", "ignore", "wont-fix"},
				Scope:     ScopeBoth,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 60, PerPRPerHour: 120},
				OutboxKey: "command.dismiss.applied",
			},
			{
				Name:      "business-logic",
				Kind:      CommandBusinessLogic,
				Aliases:   []string{"-v business-logic"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.business_logic.requested",
			},
			{
				Name:      "remember",
				Kind:      CommandRemember,
				Aliases:   []string{"learn", "keep in mind"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 30, PerPRPerHour: 30},
				OutboxKey: "command.remember.requested",
			},
			{
				Name:      "pause",
				Kind:      CommandPause,
				Aliases:   []string{"mute"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 30, PerPRPerHour: 30},
				OutboxKey: "command.pause.applied",
			},
			{
				Name:      "resume",
				Kind:      CommandResume,
				Aliases:   []string{"unmute"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 30, PerPRPerHour: 30},
				OutboxKey: "command.resume.applied",
			},
			{
				Name:      "resolve",
				Kind:      CommandResolve,
				Scope:     ScopeInline,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 60, PerPRPerHour: 100},
				OutboxKey: "command.resolve.requested",
			},
			{
				Name:      "track",
				Kind:      CommandTrack,
				Aliases:   []string{"track finding"},
				Scope:     ScopeBoth,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 60, PerPRPerHour: 100},
				OutboxKey: "command.track.applied",
			},
			{
				Name:      "fixed",
				Kind:      CommandFixed,
				Aliases:   []string{"mark fixed"},
				Scope:     ScopeBoth,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 60, PerPRPerHour: 100},
				OutboxKey: "command.fixed.applied",
			},
			{
				Name:      "configuration",
				Kind:      CommandConfiguration,
				Aliases:   []string{"show configuration", "show config", "config"},
				Scope:     ScopePRThread,
				MinRole:   RoleReader,
				RateLimit: RateLimit{PerUserPerHour: 40, PerPRPerHour: 80},
				OutboxKey: "command.configuration.requested",
			},
			{
				Name:      "generate configuration",
				Kind:      CommandGenerateConfiguration,
				Aliases:   []string{"generate config", "gen config"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 15, PerPRPerHour: 20},
				OutboxKey: "command.configuration.generate",
			},
			{
				Name:      "emit path instructions",
				Kind:      CommandEmitPathInstructions,
				Aliases:   []string{"path instructions"},
				Scope:     ScopePRThread,
				MinRole:   RoleReader,
				RateLimit: RateLimit{PerUserPerHour: 40, PerPRPerHour: 80},
				OutboxKey: "command.configuration.path_instructions",
			},
			{
				Name:      "generate project vocabulary",
				Kind:      CommandGenerateVocabulary,
				Aliases:   []string{"project vocabulary", "vocabulary"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 15, PerPRPerHour: 20},
				OutboxKey: "command.configuration.vocabulary",
			},
			{
				Name:      "approve",
				Kind:      CommandApprove,
				Aliases:   []string{"approve pr", "lgtm"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.approve.requested",
			},
			{
				Name:      "skip post-merge actions",
				Kind:      CommandSkipPostMerge,
				Aliases:   []string{"skip post merge actions", "skip post-merge"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.post_merge.skip",
			},
			{
				Name:      "rate limit",
				Kind:      CommandRateLimit,
				Aliases:   []string{"ratelimit"},
				Scope:     ScopePRThread,
				MinRole:   RoleReader,
				RateLimit: RateLimit{PerUserPerHour: 60, PerPRPerHour: 120},
				OutboxKey: "command.rate_limit.requested",
			},
			{
				Name:      "autofix",
				Kind:      CommandAutofix,
				Aliases:   []string{"auto-fix", "fix"},
				Scope:     ScopeBoth,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.autofix.requested",
			},
			{
				Name:      "local commit",
				Kind:      CommandLocalCommit,
				Aliases:   []string{"apply local commit"},
				Scope:     ScopeBoth,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.local_commit.requested",
			},
			{
				Name:      "evaluate custom pre-merge check",
				Kind:      CommandEvaluatePreMergeCheck,
				Aliases:   []string{"evaluate pre-merge check", "evaluate pre-merge checks", "evaluate checks"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.pre_merge_check.evaluate",
			},
			{
				Name:      "generate tests",
				Kind:      CommandGenerateTests,
				Aliases:   []string{"gen tests", "generate unit tests"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 15, PerPRPerHour: 15},
				OutboxKey: "artifact.generate.requested",
			},
			{
				Name:      "generate docstrings",
				Kind:      CommandGenerateDocstrings,
				Aliases:   []string{"gen docs", "generate docs"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 15, PerPRPerHour: 15},
				OutboxKey: "artifact.generate.requested",
			},
			{
				Name:      "generate diagram",
				Kind:      CommandGenerateDiagram,
				Aliases:   []string{"gen sequence", "generate sequence diagram"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 15, PerPRPerHour: 15},
				OutboxKey: "artifact.generate.requested",
			},
			{
				Name:      "explain",
				Kind:      CommandExplain,
				Aliases:   []string{"explain finding", "explain this finding"},
				Scope:     ScopeBoth,
				MinRole:   RoleReader,
				RateLimit: RateLimit{PerUserPerHour: 40, PerPRPerHour: 80},
				OutboxKey: "command.explain.requested",
			},
			{
				Name:      "plan",
				Kind:      CommandPlan,
				Aliases:   []string{"create plan", "coding plan"},
				Scope:     ScopePRThread,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 15, PerPRPerHour: 20},
				OutboxKey: "command.plan.requested",
			},
			{
				Name:      "create-ticket",
				Kind:      CommandCreateTicket,
				Aliases:   []string{"create ticket", "ticket"},
				Scope:     ScopeBoth,
				MinRole:   RoleWriter,
				RateLimit: RateLimit{PerUserPerHour: 20, PerPRPerHour: 30},
				OutboxKey: "command.ticket.requested",
			},
			{
				Name:      "status",
				Kind:      CommandStatus,
				Aliases:   []string{"help"},
				Scope:     ScopeBoth,
				MinRole:   RoleReader,
				RateLimit: RateLimit{PerUserPerHour: 60, PerPRPerHour: 120},
				OutboxKey: "command.status.requested",
			},
			{
				Name:      "chat",
				Kind:      CommandChat,
				Scope:     ScopeBoth,
				MinRole:   RoleReader,
				RateLimit: RateLimit{PerUserPerHour: 60, PerPRPerHour: 100},
				OutboxKey: "command.chat.requested",
			},
		}
		m := make(map[CommandKind]*Command, len(cmds))
		for _, c := range cmds {
			m[c.Kind] = c
		}
		defaultReg = &Registry{commands: m}
	})
	return defaultReg
}

// Get returns a registered command descriptor by kind.
func (r *Registry) Get(kind CommandKind) (*Command, bool) {
	c, ok := r.commands[kind]
	return c, ok
}

// NormalizeCommentBody strips invisible zero-width chars, preserves ASCII/Unicode graphic text, and caps length.
func NormalizeCommentBody(body string) string {
	if body == "" {
		return ""
	}
	cleaned := zeroWidthReplacer.Replace(body)
	cleaned = strings.Map(func(ru rune) rune {
		if ru == '\n' || ru == '\t' || (!unicode.IsControl(ru) && unicode.IsGraphic(ru)) {
			return ru
		}
		if unicode.IsSpace(ru) {
			return ' '
		}
		return -1
	}, cleaned)
	cleaned = strings.TrimSpace(cleaned)
	if len(cleaned) > MaxCommandBodyChars {
		cleaned = cleaned[:MaxCommandBodyChars]
	}
	return cleaned
}

// Parse deterministically classifies a PR comment into one canonical Command without side effects.
func (r *Registry) Parse(body, sender string, ctx CommentContext) Parsed {
	if IsBotAuthor(sender) {
		return Parsed{Kind: CommandNone, Valid: false, RejectionReason: "bot_sender_ignored"}
	}
	if HasStickyMarker(body) {
		return Parsed{Kind: CommandNone, Valid: false, RejectionReason: "sticky_marker_ignored"}
	}

	normalized := NormalizeCommentBody(body)
	if normalized == "" {
		return Parsed{Kind: CommandNone, Valid: false, RejectionReason: "empty_body"}
	}
	if ctx.Scope == 0 {
		ctx.Scope = ScopePRThread
	}

	// Dismiss commands may appear either anchored at start or cleanly formatted on a reply line.
	if dismissPhraseRe.MatchString(normalized) {
		reason := "FALSE_POSITIVE"
		low := strings.ToLower(normalized)
		if strings.Contains(low, "wont-fix") || strings.Contains(low, "won't fix") {
			reason = "WONT_FIX"
		}
		cmd := r.commands[CommandDismiss]
		return Parsed{
			Command:     cmd,
			Kind:        CommandDismiss,
			Mentioned:   true,
			VerbMatched: "dismiss",
			Args:        map[string]any{"reason": reason},
			Valid:       true,
		}
	}

	// Anchored slash commands (`/review`, `/scandrix review`) are allowed only in PR-thread scope.
	if sm := slashReviewLineRe.FindStringSubmatch(normalized); len(sm) >= 1 {
		if ctx.Scope&ScopePRThread == 0 {
			return Parsed{
				Kind:            CommandInvalidContext,
				Mentioned:       true,
				VerbMatched:     "/review",
				Valid:           false,
				RejectionReason: "slash_command_requires_pr_thread",
			}
		}
		return r.buildReviewParsed("/", sm[1])
	}

	// Match anchored line-start bot mention first (`@scandrix ...`, `@drixy ...`, custom handle).
	handle, rest, matched := matchAnchoredMention(normalized, ctx.BotHandles)
	if !matched {
		// Backward-compatible mid-body trigger detection during migration (review trigger phrases only).
		if containsTriggerPhrase.MatchString(normalized) {
			return r.buildReviewParsed("@scandrix", "")
		}
		return Parsed{Kind: CommandNone, Valid: false}
	}

	return r.classifyAnchoredRest(handle, rest, ctx)
}

func matchAnchoredMention(normalized string, extraHandles []string) (handle, rest string, ok bool) {
	if m := defaultMentionLineRe.FindStringSubmatch(normalized); len(m) == 3 {
		return "@" + strings.ToLower(m[1]), strings.TrimSpace(m[2]), true
	}
	if len(extraHandles) == 0 {
		return "", "", false
	}
	lines := strings.Split(normalized, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		for _, h := range extraHandles {
			cleanH := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "@"))
			if cleanH == "" {
				continue
			}
			prefix := "@" + cleanH
			if lower == prefix || (strings.HasPrefix(lower, prefix) && len(trimmed) > len(prefix) && !isHandleContinuation(trimmed[len(prefix)])) {
				rem := strings.TrimSpace(strings.TrimLeft(trimmed[len(prefix):], ":,"))
				idx := strings.Index(normalized, line)
				if idx >= 0 {
					afterLine := strings.TrimSpace(normalized[idx+len(line):])
					if afterLine != "" && rem != "" {
						rem = rem + "\n" + afterLine
					} else if afterLine != "" {
						rem = afterLine
					}
				}
				return prefix, rem, true
			}
		}
	}
	return "", "", false
}

func isHandleContinuation(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func (r *Registry) classifyAnchoredRest(handle, rest string, ctx CommentContext) Parsed {
	if rest == "" {
		return Parsed{
			Command:       r.commands[CommandChat],
			Kind:          CommandChat,
			Mentioned:     true,
			MentionHandle: handle,
			RawQuery:      "",
			Args:          map[string]any{},
			Valid:         true,
		}
	}

	firstLine := rest
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		firstLine = strings.TrimSpace(rest[:nl])
	}
	lowerFirst := strings.ToLower(firstLine)

	// 1. Business logic validation (`-v business-logic`)
	if strings.HasPrefix(lowerFirst, "-v business-logic") || strings.Contains(strings.ToLower(rest), "-v business-logic") {
		if ctx.Scope&ScopePRThread == 0 {
			return Parsed{
				Kind:            CommandInvalidContext,
				Mentioned:       true,
				MentionHandle:   handle,
				VerbMatched:     "-v business-logic",
				Valid:           false,
				RejectionReason: "business_logic_requires_pr_thread",
			}
		}
		return Parsed{
			Command:       r.commands[CommandBusinessLogic],
			Kind:          CommandBusinessLogic,
			Mentioned:     true,
			MentionHandle: handle,
			VerbMatched:   "-v business-logic",
			Args:          map[string]any{},
			Valid:         true,
		}
	}

	// 2. Review triggers (`review`, `full review`, `re-review`, `rescan`, `start-review`, `scan`)
	for _, verb := range []string{"full review", "re-review", "rereview", "rescan", "start-review", "review", "scan"} {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, verb); ok {
			p := r.buildReviewParsed(handle, rem)
			p.VerbMatched = verb
			return p
		}
	}

	// 3. Remember (`remember <rule>`, `learn <rule>`, `keep in mind <rule>`)
	for _, verb := range []string{"keep in mind", "remember", "learn"} {
		if _, ok := matchVerbPrefix(lowerFirst, firstLine, verb); ok {
			return r.validateAndBuildScoped(CommandRemember, verb, handle, restAfterVerb(rest, verb), ctx, func(arg string) Parsed {
				if arg == "" {
					return Parsed{Kind: CommandRemember, Mentioned: true, MentionHandle: handle, VerbMatched: verb, Valid: false, RejectionReason: "empty_rule_payload"}
				}
				if promptInjectionRe.MatchString(arg) {
					return Parsed{Kind: CommandRemember, Mentioned: true, MentionHandle: handle, VerbMatched: verb, Valid: false, RejectionReason: "prompt_injection_rejected"}
				}
				if len(arg) > MaxRememberRuleChars {
					arg = strings.TrimSpace(arg[:MaxRememberRuleChars])
				}
				return Parsed{
					Command:       r.commands[CommandRemember],
					Kind:          CommandRemember,
					Mentioned:     true,
					MentionHandle: handle,
					VerbMatched:   verb,
					RawQuery:      arg,
					Args:          map[string]any{"rule_text": arg},
					Valid:         true,
				}
			})
		}
	}

	// 4. Pause / Resume (`pause [path|*]`, `resume [path|*]`)
	for _, verb := range []string{"pause", "mute"} {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, verb); ok {
			return r.validateAndBuildScoped(CommandPause, verb, handle, rem, ctx, func(arg string) Parsed {
				glob := strings.TrimSpace(arg)
				if glob == "" {
					glob = "*"
				}
				return Parsed{
					Command:       r.commands[CommandPause],
					Kind:          CommandPause,
					Mentioned:     true,
					MentionHandle: handle,
					VerbMatched:   verb,
					Args:          map[string]any{"path_glob": glob},
					Valid:         true,
				}
			})
		}
	}
	for _, verb := range []string{"resume", "unmute"} {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, verb); ok {
			return r.validateAndBuildScoped(CommandResume, verb, handle, rem, ctx, func(arg string) Parsed {
				glob := strings.TrimSpace(arg)
				if glob == "" {
					glob = "*"
				}
				return Parsed{
					Command:       r.commands[CommandResume],
					Kind:          CommandResume,
					Mentioned:     true,
					MentionHandle: handle,
					VerbMatched:   verb,
					Args:          map[string]any{"path_glob": glob},
					Valid:         true,
				}
			})
		}
	}

	// 5. Resolve (`resolve [finding-id]`)
	if rem, ok := matchVerbPrefix(lowerFirst, firstLine, "resolve"); ok {
		return r.validateAndBuildScoped(CommandResolve, "resolve", handle, rem, ctx, func(arg string) Parsed {
			return Parsed{
				Command:       r.commands[CommandResolve],
				Kind:          CommandResolve,
				Mentioned:     true,
				MentionHandle: handle,
				VerbMatched:   "resolve",
				Args:          map[string]any{"finding_id": strings.Fields(arg)},
				Valid:         true,
			}
		})
	}

	// 5b. Table-driven command suite (`configuration`, `generate configuration`, `emit path instructions`,
	// `generate project vocabulary`, `track`, `fixed`, `approve`, `skip post-merge actions`, `rate limit`,
	// `autofix`, `local commit`, `evaluate custom pre-merge check`) — longest aliases ordered first.
	for _, spec := range extendedCommandSpecs {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, spec.verb); ok {
			return r.validateAndBuildScoped(spec.kind, spec.verb, handle, rem, ctx, func(arg string) Parsed {
				trimmed := strings.TrimSpace(arg)
				return Parsed{
					Command:       r.commands[spec.kind],
					Kind:          spec.kind,
					Mentioned:     true,
					MentionHandle: handle,
					VerbMatched:   spec.verb,
					RawQuery:      trimmed,
					Args:          map[string]any{"target": trimmed, "finding_id": strings.Fields(trimmed)},
					Valid:         true,
				}
			})
		}
	}

	// 6. Artifact generation (`generate unit tests`, `generate tests`, `generate docstrings`, `generate sequence diagram`, `generate diagram`)
	artifactVerbs := []struct {
		verb string
		kind CommandKind
	}{
		{"generate unit tests", CommandGenerateTests},
		{"generate tests", CommandGenerateTests},
		{"gen tests", CommandGenerateTests},
		{"generate docstrings", CommandGenerateDocstrings},
		{"generate docs", CommandGenerateDocstrings},
		{"gen docs", CommandGenerateDocstrings},
		{"generate sequence diagram", CommandGenerateDiagram},
		{"generate diagram", CommandGenerateDiagram},
		{"gen sequence", CommandGenerateDiagram},
	}
	for _, av := range artifactVerbs {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, av.verb); ok {
			return r.validateAndBuildScoped(av.kind, av.verb, handle, rem, ctx, func(arg string) Parsed {
				return Parsed{
					Command:       r.commands[av.kind],
					Kind:          av.kind,
					Mentioned:     true,
					MentionHandle: handle,
					VerbMatched:   av.verb,
					RawQuery:      arg,
					Args:          map[string]any{"target": strings.TrimSpace(arg)},
					Valid:         true,
				}
			})
		}
	}

	// 7. Create ticket (`create-ticket`, `create ticket`, `ticket`)
	for _, verb := range []string{"create-ticket", "create ticket", "ticket"} {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, verb); ok {
			return r.validateAndBuildScoped(CommandCreateTicket, verb, handle, rem, ctx, func(arg string) Parsed {
				parts := strings.Fields(arg)
				findingID := ""
				provider := ""
				if len(parts) > 0 {
					findingID = parts[0]
				}
				if len(parts) > 1 {
					provider = strings.ToLower(parts[1])
				}
				return Parsed{
					Command:       r.commands[CommandCreateTicket],
					Kind:          CommandCreateTicket,
					Mentioned:     true,
					MentionHandle: handle,
					VerbMatched:   verb,
					Args:          map[string]any{"finding_id": findingID, "provider": provider},
					Valid:         true,
				}
			})
		}
	}

	// 8. Explain (`explain this finding`, `explain finding`, `explain`) — keep conversational `"why ..."` questions in CommandChat!
	for _, verb := range []string{"explain this finding", "explain finding", "explain"} {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, verb); ok {
			return Parsed{
				Command:       r.commands[CommandExplain],
				Kind:          CommandExplain,
				Mentioned:     true,
				MentionHandle: handle,
				VerbMatched:   verb,
				RawQuery:      strings.TrimSpace(rem),
				Args:          map[string]any{"target": strings.TrimSpace(rem)},
				Valid:         true,
			}
		}
	}

	// 9. Status / Help
	for _, verb := range []string{"status", "help"} {
		if rem, ok := matchVerbPrefix(lowerFirst, firstLine, verb); ok && strings.TrimSpace(rem) == "" {
			return Parsed{
				Command:       r.commands[CommandStatus],
				Kind:          CommandStatus,
				Mentioned:     true,
				MentionHandle: handle,
				VerbMatched:   verb,
				Args:          map[string]any{},
				Valid:         true,
			}
		}
	}

	// 10. Safe fallback: conversational Q&A (never escalates unknown text to review or write verbs).
	return Parsed{
		Command:       r.commands[CommandChat],
		Kind:          CommandChat,
		Mentioned:     true,
		MentionHandle: handle,
		VerbMatched:   "chat",
		RawQuery:      rest,
		Args:          map[string]any{"query": rest},
		Valid:         true,
	}
}

func (r *Registry) validateAndBuildScoped(
	kind CommandKind,
	verb string,
	handle string,
	arg string,
	ctx CommentContext,
	build func(string) Parsed,
) Parsed {
	cmd := r.commands[kind]
	if cmd != nil && (ctx.Scope&cmd.Scope == 0) {
		return Parsed{
			Kind:            CommandInvalidContext,
			Mentioned:       true,
			MentionHandle:   handle,
			VerbMatched:     verb,
			Valid:           false,
			RejectionReason: "invalid_command_scope",
		}
	}
	return build(arg)
}

func (r *Registry) buildReviewParsed(handle, rem string) Parsed {
	var flags []string
	if flagForceRe.MatchString(rem) {
		flags = append(flags, "--force")
	}
	if flagHeavyRe.MatchString(rem) {
		flags = append(flags, "--heavy")
	}
	return Parsed{
		Command:       r.commands[CommandReview],
		Kind:          CommandReview,
		Mentioned:     true,
		MentionHandle: handle,
		VerbMatched:   "review",
		RawQuery:      strings.TrimSpace(rem),
		Flags:         flags,
		Args:          map[string]any{"directive": strings.TrimSpace(rem)},
		Valid:         true,
	}
}

type extendedVerbSpec struct {
	verb string
	kind CommandKind
}

var extendedCommandSpecs = []extendedVerbSpec{
	{"evaluate custom pre-merge check", CommandEvaluatePreMergeCheck},
	{"evaluate pre-merge checks", CommandEvaluatePreMergeCheck},
	{"evaluate pre-merge check", CommandEvaluatePreMergeCheck},
	{"evaluate checks", CommandEvaluatePreMergeCheck},
	{"generate project vocabulary", CommandGenerateVocabulary},
	{"project vocabulary", CommandGenerateVocabulary},
	{"vocabulary", CommandGenerateVocabulary},
	{"generate configuration", CommandGenerateConfiguration},
	{"generate config", CommandGenerateConfiguration},
	{"gen config", CommandGenerateConfiguration},
	{"show configuration", CommandConfiguration},
	{"configuration", CommandConfiguration},
	{"show config", CommandConfiguration},
	{"config", CommandConfiguration},
	{"emit path instructions", CommandEmitPathInstructions},
	{"path instructions", CommandEmitPathInstructions},
	{"skip post-merge actions", CommandSkipPostMerge},
	{"skip post merge actions", CommandSkipPostMerge},
	{"skip post-merge", CommandSkipPostMerge},
	{"apply local commit", CommandLocalCommit},
	{"local commit", CommandLocalCommit},
	{"track finding", CommandTrack},
	{"track", CommandTrack},
	{"mark fixed", CommandFixed},
	{"fixed", CommandFixed},
	{"approve pr", CommandApprove},
	{"approve", CommandApprove},
	{"lgtm", CommandApprove},
	{"rate limit", CommandRateLimit},
	{"ratelimit", CommandRateLimit},
	{"auto-fix", CommandAutofix},
	{"autofix", CommandAutofix},
	{"fix", CommandAutofix},
}

func matchVerbPrefix(lowerFirst, rawFirst, verb string) (string, bool) {
	if lowerFirst == verb {
		return "", true
	}
	if strings.HasPrefix(lowerFirst, verb) && len(rawFirst) > len(verb) {
		next := rawFirst[len(verb)]
		if next == ' ' || next == '\t' || next == ':' {
			return strings.TrimSpace(strings.TrimLeft(rawFirst[len(verb):], ":")), true
		}
	}
	return "", false
}

func restAfterVerb(fullRest, verb string) string {
	lower := strings.ToLower(fullRest)
	if !strings.HasPrefix(lower, verb) {
		return strings.TrimSpace(fullRest)
	}
	return strings.TrimSpace(strings.TrimLeft(fullRest[len(verb):], ": \t"))
}
