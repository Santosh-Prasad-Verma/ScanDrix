package commands

import (
	"log/slog"
	"os"
	"strings"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	shadowEvalTotal       atomic.Int64
	shadowDivergenceTotal atomic.Int64

	promShadowDivergence = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "scandrix",
		Subsystem: "commands",
		Name:      "shadow_divergence_total",
		Help:      "Counts decision differences between legacy comment matchers and canonical commands.Registry during shadow mode.",
	}, []string{"surface", "legacy_decision", "registry_kind"})
)

// IsShadowModeEnabled checks SCANDRIX_COMMAND_REGISTRY_SHADOW (defaults to true during Sprint 1 rollout).
func IsShadowModeEnabled() bool {
	val := strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_COMMAND_REGISTRY_SHADOW")))
	if val == "" {
		return true
	}
	return val == "true" || val == "1" || val == "yes"
}

// RecordShadowComparison evaluates DefaultRegistry alongside a legacy matcher decision without logging raw user text.
func RecordShadowComparison(surface, body, sender string, ctx CommentContext, legacyMatched bool, legacyDecision string) Parsed {
	parsed := DefaultRegistry().Parse(body, sender, ctx)
	if !IsShadowModeEnabled() {
		return parsed
	}
	shadowEvalTotal.Add(1)

	registryMatched := parsed.Valid && (parsed.Kind == CommandReview || parsed.Kind == CommandDismiss ||
		parsed.Kind == CommandBusinessLogic || parsed.Kind == CommandChat ||
		parsed.Kind == CommandRemember || parsed.Kind == CommandPause ||
		parsed.Kind == CommandResume || parsed.Kind == CommandResolve)

	diverged := false
	switch surface {
	case "trigger_comment":
		diverged = legacyMatched != (parsed.Valid && parsed.Kind == CommandReview)
	case "dismiss_parser":
		diverged = legacyMatched != (parsed.Valid && parsed.Kind == CommandDismiss)
	case "git_chat":
		diverged = legacyMatched != registryMatched
	}

	if diverged {
		shadowDivergenceTotal.Add(1)
		promShadowDivergence.WithLabelValues(surface, legacyDecision, string(parsed.Kind)).Inc()
		slog.Warn("CommandRegistry shadow divergence detected",
			"surface", surface,
			"legacy_decision", legacyDecision,
			"registry_kind", string(parsed.Kind),
			"registry_valid", parsed.Valid,
		)
	}
	return parsed
}

// ShadowStats returns total shadow evaluations and divergences observed in-process.
func ShadowStats() (total int64, divergences int64) {
	return shadowEvalTotal.Load(), shadowDivergenceTotal.Load()
}
