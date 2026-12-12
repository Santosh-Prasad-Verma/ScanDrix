package conversation

import (
	"context"
	"testing"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/persistence"
)

func TestConversationAgentProvider_DisablesHostToolsInProduction(t *testing.T) {
	for _, envVal := range []string{"production", "staging"} {
		t.Run(envVal, func(t *testing.T) {
			t.Setenv("APP_ENV", envVal)

			store := persistence.NewInMemoryConversationStore(10)
			var recordedSpec contracts.AgentSpec
			runner := &mockAgentRunner{
				runFn: func(ctx context.Context, spec contracts.AgentSpec, input contracts.AgentRunInput, toolCtx contracts.ToolContext) (*contracts.RunState, error) {
					recordedSpec = spec
					return &contracts.RunState{
						Status: contracts.StatusCompleted,
						Steps: []contracts.RunStep{
							{
								Index: 0,
								Message: contracts.AgentMessage{
									Role:    contracts.RoleAssistant,
									Content: "No host tools available.",
								},
							},
						},
					}, nil
				},
			}

			provider := NewConversationAgentProvider(runner, store, ConversationAgentOptions{
				DefaultSandboxRoot: t.TempDir(),
			})

			_, err := provider.Execute(context.Background(), ConversationRequest{
				Prompt:         "Inspect files",
				OrganizationID: "org-1",
				TeamID:         "team-1",
				ThreadID:       "thread-prod",
				SandboxRoot:    t.TempDir(),
			})
			if err != nil {
				t.Fatalf("Execute failed: %v", err)
			}

			for _, tl := range recordedSpec.Tools.List() {
				switch tl.Name() {
				case "grep", "readFile", "listDir", "exec":
					t.Errorf("host fallback tool %q must not be attached in %s without RemoteCommands", tl.Name(), envVal)
				}
			}
		})
	}
}
