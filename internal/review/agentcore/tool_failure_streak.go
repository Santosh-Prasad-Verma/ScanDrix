// ScanDrix AI - Consecutive Tool Failure Streak Breaker
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package agentcore

import (
	"fmt"
	"sync"

	"github.com/scandrix/backend/internal/agentharness/contracts"
)

const (
	// DefaultToolFailureStreakLimit caps consecutive failing calls per (task/agent, toolName)
	// before skipping execution cleanly (Alibaba open-code-review tool_failure_streak pattern).
	DefaultToolFailureStreakLimit = 3
)

// ToolFailureStreakTracker counts consecutive errors per (taskKey, toolName).
// A successful call resets that tool's streak back to zero.
type ToolFailureStreakTracker struct {
	mu      sync.Mutex
	limit   int
	streaks map[string]int
}

// NewToolFailureStreakTracker creates a thread-safe failure streak breaker.
func NewToolFailureStreakTracker(limit int) *ToolFailureStreakTracker {
	if limit <= 0 {
		limit = DefaultToolFailureStreakLimit
	}
	return &ToolFailureStreakTracker{
		limit:   limit,
		streaks: make(map[string]int),
	}
}

func streakKey(taskKey, toolName string) string {
	return taskKey + "\x00" + toolName
}

// IsBlocked reports whether (taskKey, toolName) has reached the consecutive failure cap.
func (t *ToolFailureStreakTracker) IsBlocked(taskKey, toolName string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.streaks[streakKey(taskKey, toolName)] >= t.limit
}

// RecordSuccess clears the failure streak for (taskKey, toolName).
func (t *ToolFailureStreakTracker) RecordSuccess(taskKey, toolName string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.streaks, streakKey(taskKey, toolName))
}

// RecordFailure increments the failure streak and returns the new consecutive count.
func (t *ToolFailureStreakTracker) RecordFailure(taskKey, toolName string) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	k := streakKey(taskKey, toolName)
	t.streaks[k]++
	return t.streaks[k]
}

// SkipMessage returns the structured non-retrying skip message once a tool is tripped.
func (t *ToolFailureStreakTracker) SkipMessage(toolName string) string {
	return fmt.Sprintf(
		"Tool %q skipped after %d consecutive failures in this task. Do NOT call %q again; proceed using evidence already gathered or conclude without speculating.",
		toolName, t.limit, toolName,
	)
}

// streakGuardedTool wraps an AgentTool with per-(RunID, toolName) consecutive failure circuit breaking.
type streakGuardedTool struct {
	inner   contracts.AgentTool
	tracker *ToolFailureStreakTracker
}

// WrapToolWithFailureStreak wraps a tool so repeated failing calls trip cleanly at limit:
// Failure 1 -> plain error; Failure 2 -> explicit retry warning; Failure 3+ -> skipped cleanly.
func WrapToolWithFailureStreak(inner contracts.AgentTool, tracker *ToolFailureStreakTracker) contracts.AgentTool {
	if inner == nil || tracker == nil {
		return inner
	}
	return &streakGuardedTool{inner: inner, tracker: tracker}
}

func (g *streakGuardedTool) Name() string                      { return g.inner.Name() }
func (g *streakGuardedTool) Description() string               { return g.inner.Description() }
func (g *streakGuardedTool) InputSchema() contracts.JSONSchema { return g.inner.InputSchema() }
func (g *streakGuardedTool) Strict() bool                      { return g.inner.Strict() }

func (g *streakGuardedTool) Execute(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
	taskKey := ctx.RunID
	toolName := g.inner.Name()

	if g.tracker.IsBlocked(taskKey, toolName) {
		return contracts.ToolResult{
			Output:  g.tracker.SkipMessage(toolName),
			IsError: true,
		}, nil
	}

	res, err := g.inner.Execute(ctx, input)
	if err != nil || res.IsError {
		count := g.tracker.RecordFailure(taskKey, toolName)
		if count >= g.tracker.limit {
			msg := g.tracker.SkipMessage(toolName)
			if res.Output != "" {
				res.Output = res.Output + "\n" + msg
			} else if err != nil {
				res.Output = err.Error() + "\n" + msg
			} else {
				res.Output = msg
			}
			res.IsError = true
			return res, nil
		}
		if count == g.tracker.limit-1 {
			warn := fmt.Sprintf("\n[WARNING: %q has failed %d consecutive times. Next failure will disable this tool for this task — double-check arguments or switch to an alternative tool.]", toolName, count)
			if res.Output != "" {
				res.Output += warn
			} else if err != nil {
				res.Output = err.Error() + warn
				res.IsError = true
				return res, nil
			}
		}
		return res, err
	}

	g.tracker.RecordSuccess(taskKey, toolName)
	return res, nil
}
