// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package agentcore

import (
	"context"
	"testing"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	agentSkills "github.com/scandrix/backend/internal/agents/skills"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildFinderToolRegistry_IncludesLoadSkillTool(t *testing.T) {
	reg, cache := BuildFinderToolRegistry(FinderToolRegistryOptions{})
	require.NotNil(t, cache)

	tool, ok := reg.Get(agentSkills.LoadSkillToolName)
	require.True(t, ok, "expected loadSkill tool to be registered by default")

	res, err := tool.Execute(contracts.ToolContext{Context: context.Background()}, map[string]any{
		"skills": []any{"idor", "scandrix-playbook-ssrf"},
	})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.Contains(t, res.Output, "## Skill: scandrix-playbook-idor")
	assert.Contains(t, res.Output, "## Skill: scandrix-playbook-ssrf")

	regDisabled, _ := BuildFinderToolRegistry(FinderToolRegistryOptions{DisableLoadSkill: true})
	_, hasLoadSkill := regDisabled.Get(agentSkills.LoadSkillToolName)
	assert.False(t, hasLoadSkill)
}
