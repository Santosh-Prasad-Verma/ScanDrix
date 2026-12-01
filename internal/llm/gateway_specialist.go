package llm

import (
	"context"
	"fmt"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/tokens"
)

// ResolveReviewSlot resolves the concrete provider/model slot for a review request using
// stored workspace BYOK configuration, transient provider keys, or gateway managed defaults,
// and enforces workspace regional data sovereignty before returning.
func (g *Gateway) ResolveReviewSlot(req ReviewRequest) (*byok.NormalizedModel, error) {
	var slot *byok.NormalizedModel
	if req.BYOKConfig != nil {
		slot, _, _ = byok.ResolveTaskSlot(req.BYOKConfig, byok.TaskCodeReview, "", "")
	}

	if slot == nil {
		env := byok.LoadEnvLLMConfig()
		if req.BYOKOpenAIKey != "" {
			env.OpenAIKey = req.BYOKOpenAIKey
		}
		if req.BYOKAnthropicKey != "" {
			env.AnthropicKey = req.BYOKAnthropicKey
		}
		if req.BYOKGeminiKey != "" {
			env.GeminiKey = req.BYOKGeminiKey
		}
		if req.BYOKDeepSeekKey != "" {
			env.NovitaKey = req.BYOKDeepSeekKey
		}
		if req.BYOKOpenRouterKey != "" {
			env.OpenRouterKey = req.BYOKOpenRouterKey
		}
		if req.BaseURL != "" {
			env.OpenAIBaseURL = req.BaseURL
		}
		if req.Model != "" {
			env.DefaultModel = req.Model
		}
		if g.openAIKey != "" && env.OpenAIKey == "" {
			env.OpenAIKey = g.openAIKey
		}
		if g.openAIBaseURL != "" && env.OpenAIBaseURL == "" {
			env.OpenAIBaseURL = g.openAIBaseURL
		}
		if g.localEndpoint != "" && env.OpenAIBaseURL == "" {
			env.OpenAIBaseURL = g.localEndpoint
		}
		if env.OpenAIBaseURL != "" && env.OpenAIKey == "" {
			env.OpenAIKey = "local"
		}
		if g.anthropicKey != "" && env.AnthropicKey == "" {
			env.AnthropicKey = g.anthropicKey
		}
		if g.geminiKey != "" && env.GeminiKey == "" {
			env.GeminiKey = g.geminiKey
		}
		if g.mistralKey != "" && env.MistralKey == "" {
			env.MistralKey = g.mistralKey
		}
		if g.groqKey != "" && env.GroqKey == "" {
			env.GroqKey = g.groqKey
		}
		if g.cohereKey != "" && env.CohereKey == "" {
			env.CohereKey = g.cohereKey
		}
		slot = byok.ResolveManagedSlotFromConfig(env)
	}

	if slot == nil {
		slot = g.resolveDefaultSlot()
	}
	if slot != nil && req.Model != "" {
		slot.Model = req.Model
	}
	if slot == nil {
		res := byok.ResolveManagedSlot(req.Model, byok.ByokModelOptions{})
		slot = res.SlotFromResolution()
	}

	if err := EnforceSovereigntyPolicy(slot, req.Sovereignty); err != nil {
		return nil, err
	}
	return slot, nil
}

// RunSpecialistPrompt executes a specialist text/JSON prompt against the resolved BYOK or managed
// model slot while honoring workspace sovereignty policies.
func (g *Gateway) RunSpecialistPrompt(ctx context.Context, req ReviewRequest, systemPrompt, userPrompt string) (string, tokens.TokenUsage, string, error) {
	slot, err := g.ResolveReviewSlot(req)
	if err != nil {
		return "", tokens.TokenUsage{}, "", err
	}

	res, err := RunTextReviewCall(ctx, TextReviewCallParams{
		BaseReviewCallParams: BaseReviewCallParams{
			Slot:                 slot,
			System:               systemPrompt,
			User:                 userPrompt,
			RunName:              "scandrix-specialist-review",
			OrganizationID:       req.WorkspaceID.String(),
			Sovereignty:          req.Sovereignty,
			DefaultModelOverride: req.Model,
		},
	})
	if err != nil {
		return "", tokens.TokenUsage{}, "", fmt.Errorf("specialist llm invocation failed: %w", err)
	}
	if res == nil {
		return "", tokens.TokenUsage{}, "", fmt.Errorf("specialist llm returned empty result")
	}

	modelName := res.SlotUsed.Model
	if modelName == "" {
		modelName = res.Identity.Model
	}
	if modelName == "" && slot != nil {
		modelName = slot.Model
	}
	return res.Text, res.Usage, modelName, nil
}
