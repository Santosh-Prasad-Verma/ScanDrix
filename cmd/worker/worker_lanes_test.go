package main

import (
	"testing"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/internal/queue"
	"github.com/stretchr/testify/assert"
)

func TestResolveExecutionLane_IsolatesFastCommandsFromHeavyReviews(t *testing.T) {
	fastCases := []struct {
		eventType string
		cmdKind   commands.CommandKind
	}{
		{"scm.pull_request.comment_trigger", commands.CommandRemember},
		{"scm.pull_request.comment_trigger", commands.CommandPause},
		{"scm.pull_request.comment_trigger", commands.CommandResume},
		{"scm.pull_request.comment_trigger", commands.CommandResolve},
		{"scm.pull_request.comment_trigger", commands.CommandStatus},
		{"scm.pull_request.comment_trigger", commands.CommandExplain},
		{"scm.pull_request.comment_trigger", commands.CommandConfiguration},
		{"scm.pull_request.comment_trigger", commands.CommandTrack},
		{"scm.pull_request.comment_trigger", commands.CommandFixed},
		{"scm.pull_request.comment_trigger", commands.CommandApprove},
		{"scm.pull_request.comment_trigger", commands.CommandSkipPostMerge},
		{"scm.pull_request.comment_trigger", commands.CommandRateLimit},
		{"command.remember.requested", ""},
		{"fast.comment.reply", ""},
	}
	for _, tc := range fastCases {
		q, lane := ResolveExecutionLane(tc.eventType, tc.cmdKind)
		assert.Equal(t, queue.FastCommandQueue, q, "event=%s cmd=%s", tc.eventType, tc.cmdKind)
		assert.Equal(t, LaneFast, lane)
	}

	heavyCases := []struct {
		eventType string
		cmdKind   commands.CommandKind
	}{
		{"scm.pull_request.opened", ""},
		{"scm.pull_request.synchronize", ""},
		{"scm.pull_request.comment_trigger", commands.CommandReview},
		{"scm.pull_request.comment_trigger", commands.CommandGenerateTests},
		{"scm.pull_request.comment_trigger", commands.CommandGenerateDiagram},
		{"scm.pull_request.comment_trigger", commands.CommandGenerateConfiguration},
		{"scm.pull_request.comment_trigger", commands.CommandAutofix},
		{"scm.pull_request.comment_trigger", commands.CommandEvaluatePreMergeCheck},
	}
	for _, tc := range heavyCases {
		q, lane := ResolveExecutionLane(tc.eventType, tc.cmdKind)
		assert.Equal(t, queue.ReviewTaskQueue, q, "event=%s cmd=%s", tc.eventType, tc.cmdKind)
		assert.Equal(t, LaneHeavy, lane)
	}
}

func TestWorkerLaneConfigFromEnv(t *testing.T) {
	t.Setenv("WORKER_FAST_CONCURRENCY", "12")
	t.Setenv("WORKER_HEAVY_CONCURRENCY", "6")

	lanes := WorkerLaneConfigFromEnv(&config.Config{WorkerConcurrency: 4})
	assert.Equal(t, 12, lanes.FastConcurrency)
	assert.Equal(t, 6, lanes.HeavyConcurrency)

	// Invalid/out-of-bounds overrides fall back safely
	t.Setenv("WORKER_FAST_CONCURRENCY", "0")
	t.Setenv("WORKER_HEAVY_CONCURRENCY", "999999")
	lanes = WorkerLaneConfigFromEnv(&config.Config{WorkerConcurrency: 5})
	assert.Equal(t, 8, lanes.FastConcurrency)
	assert.Equal(t, 5, lanes.HeavyConcurrency)
}
