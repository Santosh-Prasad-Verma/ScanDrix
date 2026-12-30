// ScanDrix AI - Agent Harness Architecture
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package verify_test

import (
	"testing"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/tools"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/verify"
	"github.com/stretchr/testify/assert"
)

func TestBuildVerifierAgentSpec(t *testing.T) {
	spec := verify.BuildVerifierAgentSpec(verify.BuildVerifierAgentSpecParams{
		SystemPrompt: "Verify this finding strictly.",
		Tools:        tools.NewInMemoryToolRegistry(),
		MaxSteps:     5,
	})

	assert.Equal(t, "verifier", spec.ID)
	assert.Equal(t, verify.VerifyDoneTool, spec.ResultToolName)
	assert.Equal(t, 5, spec.MaxSteps)

	// Ensure submitVerdict tool was automatically appended
	_, ok := spec.Tools.Get(verify.VerifyDoneTool)
	assert.True(t, ok)
}

func TestExtractVerdict(t *testing.T) {
	t.Run("extracts keep: false when explicitly refuted", func(t *testing.T) {
		state := &contracts.RunState{
			Artifacts: []contracts.Artifact{
				{
					Type: verify.VerifyDoneTool,
					Payload: map[string]any{
						"keep":       false,
						"rationale":  "Finding refuted: null check exists at line 10.",
						"confidence": "high",
					},
				},
			},
		}

		v := verify.ExtractVerdict(state)
		assert.False(t, v.Keep)
		assert.Equal(t, "high", v.Confidence)
		assert.Contains(t, v.Rationale, "Finding refuted")
	})

	t.Run("fail-closed default: keep=false when no parseable verdict", func(t *testing.T) {
		state := &contracts.RunState{
			Artifacts: []contracts.Artifact{},
		}

		v := verify.ExtractVerdict(state)
		assert.False(t, v.Keep, "must fail-closed on absent or unparseable verdict")
		assert.Equal(t, "unverified", v.Confidence)
		assert.Contains(t, v.Rationale, "withheld from inline posting")
	})

	t.Run("accepts string boolean keep and fenced final-text JSON fallback", func(t *testing.T) {
		state := &contracts.RunState{
			Steps: []contracts.RunStep{
				{
					Message: contracts.AgentMessage{
						Role:    contracts.RoleAssistant,
						Content: "```json\n{\"keep\":\"true\",\"rationale\":\"Confirmed deref at line 12\",\"confidence\":\"HIGH\"}\n```",
					},
				},
			},
		}
		v := verify.ExtractVerdict(state)
		assert.True(t, v.Keep)
		assert.Equal(t, "high", v.Confidence)
		assert.Contains(t, v.Rationale, "Confirmed deref")

		// Prose JSON without rationale must fail closed.
		bad := &contracts.RunState{
			Steps: []contracts.RunStep{{Message: contracts.AgentMessage{Role: contracts.RoleAssistant, Content: `{"keep":true}`}}},
		}
		assert.False(t, verify.ExtractVerdict(bad).Keep)
	})
}
