// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package runner_test

import (
	"context"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGoAgentRunner_TrailingControlTokensSelfHeal(t *testing.T) {
	var receivedInput any
	recordingTool := &mockToolWithInput{
		name: "grep",
		execFn: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
			receivedInput = input
			return contracts.ToolResult{Output: "ok"}, nil
		},
	}
	registry := tools.NewInMemoryToolRegistry(recordingTool)

	invoker := func(ctx context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
		return &runner.ModelTurnResult{
			ToolCalls: []contracts.ToolCallRecord{
				{
					ID:    "heal-trailing",
					Name:  "grep",
					Input: `{"pattern": "auth { brace }"} <|start|><|channel|>final<|message|> {"trailing": "}"}`,
				},
			},
		}, nil
	}

	agentRunner := runner.NewGoAgentRunner(invoker)
	spec := contracts.AgentSpec{
		ID:       "healer-trailing",
		Tools:    registry,
		MaxSteps: 1,
	}

	_, err := agentRunner.Run(context.Background(), spec, contracts.AgentRunInput{Prompt: "test"}, contracts.ToolContext{
		RunID:   "heal-trailing-1",
		Context: context.Background(),
	})
	require.NoError(t, err)
	inputMap, ok := receivedInput.(map[string]any)
	require.True(t, ok, "expected map from balanced JSON extraction, got %T", receivedInput)
	assert.Equal(t, "auth { brace }", inputMap["pattern"])
}

func TestGoAgentRunner_ToolFailureStreakEscalationAndReset(t *testing.T) {
	attempts := 0
	flakyTool := &mockToolWithInput{
		name: "gitDiff",
		execFn: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
			attempts++
			if attempts <= 3 {
				return contracts.ToolResult{Output: "path missing", IsError: true}, nil
			}
			return contracts.ToolResult{Output: "diff ok"}, nil
		},
	}
	registry := tools.NewInMemoryToolRegistry(flakyTool)

	turn := 0
	invoker := func(ctx context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
		turn++
		if turn <= 5 {
			return &runner.ModelTurnResult{
				ToolCalls: []contracts.ToolCallRecord{
					{ID: "call-" + string(rune('0'+turn)), Name: "gitDiff", Input: map[string]any{"path": "x.go"}},
				},
			}, nil
		}
		return &runner.ModelTurnResult{Text: "done"}, nil
	}

	agentRunner := runner.NewGoAgentRunner(invoker)
	spec := contracts.AgentSpec{
		ID:       "streak-tester",
		Tools:    registry,
		MaxSteps: 6,
	}

	state, err := agentRunner.Run(context.Background(), spec, contracts.AgentRunInput{Prompt: "go"}, contracts.ToolContext{
		RunID:   "streak-run",
		Context: context.Background(),
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(state.Steps), 5)

	// Step 1: plain error
	rec1 := state.Steps[0].Message.ToolCalls[0]
	assert.True(t, rec1.IsError)
	assert.Equal(t, "path missing", rec1.Output)

	// Step 2: repeat warning
	rec2 := state.Steps[1].Message.ToolCalls[0]
	assert.True(t, rec2.IsError)
	assert.Contains(t, rec2.Output, "second consecutive failure")

	// Step 3: skipped without infinite loop error
	rec3 := state.Steps[2].Message.ToolCalls[0]
	assert.False(t, rec3.IsError)
	assert.True(t, strings.Contains(rec3.Output, "skipped"))

	// Step 4: succeeds and resets streak
	rec4 := state.Steps[3].Message.ToolCalls[0]
	assert.False(t, rec4.IsError)
	assert.Equal(t, "diff ok", rec4.Output)

	// Trace recorded escalation event
	var sawEscalation bool
	for _, ev := range state.Trace {
		if ev.Kind == "tool.failure_streak_escalated" {
			sawEscalation = true
		}
	}
	assert.True(t, sawEscalation)
}
