package llm

import (
	"testing"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveAgentToolChoice(t *testing.T) {
	multi := []kernel.ToolDefinition{{Name: "readFile"}, {Name: "submitVerdict"}}
	single := []kernel.ToolDefinition{{Name: "submitVerdict"}}

	// Multiple tools stay auto so the agent can explore.
	assert.Equal(t, "auto", resolveAgentToolChoice(byok.NormalizedModel{Provider: "openai", Model: "gpt-4o"}, multi))

	// OpenAI/OpenRouter force the single terminal tool using function wire format.
	gotOR, ok := resolveAgentToolChoice(byok.NormalizedModel{Provider: "openrouter", Model: "nvidia/nemotron-3-ultra-550b-a55b:free"}, single).(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "function", gotOR["type"])
	assert.Equal(t, map[string]any{"name": "submitVerdict"}, gotOR["function"])

	// Anthropic uses {type: "tool", name: ...}.
	gotAnth, ok := resolveAgentToolChoice(byok.NormalizedModel{Provider: "anthropic", Model: "claude-sonnet-4-5"}, single).(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "tool", gotAnth["type"])
	assert.Equal(t, "submitVerdict", gotAnth["name"])

	// Gemini uses functionCallingConfig.
	gotGem, ok := resolveAgentToolChoice(byok.NormalizedModel{Provider: "gemini", Model: "gemini-2.5-flash"}, single).(map[string]any)
	require.True(t, ok)
	cfg, ok := gotGem["functionCallingConfig"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "ANY", cfg["mode"])
	assert.Equal(t, []string{"submitVerdict"}, cfg["allowedFunctionNames"])

	// GLM-5.3 declares ForcedToolChoiceSupported=false -> must stay "auto".
	assert.Equal(t, "auto", resolveAgentToolChoice(byok.NormalizedModel{Provider: "zai", Model: "glm-5.3"}, single))
}
