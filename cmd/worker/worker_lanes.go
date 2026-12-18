package main

import (
	"os"
	"strconv"
	"strings"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/internal/queue"
)

// WorkerLane identifies isolated execution pools preventing interactive PR commands
// from queueing behind heavy multi-agent code reviews.
type WorkerLane string

const (
	LaneFast  WorkerLane = "fast"
	LaneHeavy WorkerLane = "heavy"
)

// WorkerLaneConfig defines separate concurrency budgets for fast interactive commands
// versus long-running deep review jobs.
type WorkerLaneConfig struct {
	FastConcurrency  int
	HeavyConcurrency int
}

// WorkerLaneConfigFromEnv resolves fast/heavy lane concurrency limits from environment configuration.
func WorkerLaneConfigFromEnv(cfg *config.Config) WorkerLaneConfig {
	heavy := 4
	if cfg != nil && cfg.WorkerConcurrency > 0 {
		heavy = cfg.WorkerConcurrency
	}
	fast := 8
	if raw := strings.TrimSpace(os.Getenv("WORKER_FAST_CONCURRENCY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 128 {
			fast = n
		}
	}
	if raw := strings.TrimSpace(os.Getenv("WORKER_HEAVY_CONCURRENCY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 128 {
			heavy = n
		}
	}
	return WorkerLaneConfig{
		FastConcurrency:  fast,
		HeavyConcurrency: heavy,
	}
}

// ResolveExecutionLane chooses between FastCommandQueue and ReviewTaskQueue for a webhook/command event.
func ResolveExecutionLane(eventType string, cmdKind commands.CommandKind) (queueName string, lane WorkerLane) {
	cleanEvent := strings.ToLower(strings.TrimSpace(eventType))
	switch cmdKind {
	case commands.CommandRemember,
		commands.CommandPause,
		commands.CommandResume,
		commands.CommandResolve,
		commands.CommandStatus,
		commands.CommandDismiss,
		commands.CommandCreateTicket,
		commands.CommandExplain,
		commands.CommandChat,
		commands.CommandConfiguration,
		commands.CommandEmitPathInstructions,
		commands.CommandTrack,
		commands.CommandFixed,
		commands.CommandApprove,
		commands.CommandSkipPostMerge,
		commands.CommandRateLimit:
		return queue.FastCommandQueue, LaneFast
	case commands.CommandReview,
		commands.CommandBusinessLogic,
		commands.CommandGenerateTests,
		commands.CommandGenerateDocstrings,
		commands.CommandGenerateDiagram,
		commands.CommandGenerateConfiguration,
		commands.CommandGenerateVocabulary,
		commands.CommandAutofix,
		commands.CommandLocalCommit,
		commands.CommandEvaluatePreMergeCheck:
		return queue.ReviewTaskQueue, LaneHeavy
	}

	if strings.HasPrefix(cleanEvent, "command.") || strings.HasPrefix(cleanEvent, "fast.") || cleanEvent == "ide.review.requested" {
		return queue.FastCommandQueue, LaneFast
	}
	return queue.ReviewTaskQueue, LaneHeavy
}
