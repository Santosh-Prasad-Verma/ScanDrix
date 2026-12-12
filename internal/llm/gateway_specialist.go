package llm

import (
	"context"
	"fmt"
	"strings"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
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

	customerPinned := requestHasCustomerPin(req)
	if slot == nil {
		var env byok.EnvLLMConfig
		if !customerPinned && !req.RequireBYOK {
			env = byok.LoadEnvLLMConfig()
		}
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
		} else if customerPinned {
			switch {
			case req.BYOKAnthropicKey != "":
				env.DefaultModel = "claude-sonnet-4-20250514"
			case req.BYOKGeminiKey != "":
				env.DefaultModel = "gemini-2.5-flash"
			case req.BYOKOpenAIKey != "":
				env.DefaultModel = "gpt-4o-mini"
			case req.BYOKOpenRouterKey != "":
				env.DefaultModel = "deepseek/deepseek-chat"
			case req.BYOKDeepSeekKey != "":
				env.DefaultModel = "deepseek/deepseek-chat"
			}
		}
		if !customerPinned && !req.RequireBYOK {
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
		}
		slot = byok.ResolveManagedSlotFromConfig(env)
	}

	if slot == nil && !customerPinned && !req.RequireBYOK {
		slot = g.resolveDefaultSlot()
	}
	if slot != nil && req.Model != "" {
		slot.Model = req.Model
	}
	if slot == nil && !customerPinned && !req.RequireBYOK {
		res := byok.ResolveManagedSlot(req.Model, byok.ByokModelOptions{})
		slot = res.SlotFromResolution()
	}

	if err := EnforceSovereigntyPolicy(slot, req.Sovereignty); err != nil {
		return nil, err
	}
	return slot, nil
}

// RunSpecialistPrompt executes a specialist text/JSON prompt against the resolved BYOK or managed
// model slot while honoring workspace sovereignty policies and cascading automatically across
// configured fallback providers on quota, rate-limit (429), or transient provider failures.
func (g *Gateway) RunSpecialistPrompt(ctx context.Context, req ReviewRequest, systemPrompt, userPrompt string) (string, tokens.TokenUsage, string, error) {
	candidates, err := g.ResolveReviewSlotCandidates(req)
	if err != nil {
		return "", tokens.TokenUsage{}, "", err
	}

	var accumulated strings.Builder
	var totalUsage tokens.TokenUsage
	var finalModelName string

	for hop := 0; hop < 3; hop++ {
		var turnHistory []kernel.ChatMessage
		currentUser := userPrompt
		if accumulated.Len() > 0 {
			turnHistory = []kernel.ChatMessage{
				{Role: "user", Content: userPrompt},
				{Role: "assistant", Content: accumulated.String()},
			}
			currentUser = "Continue directly from where your previous response stopped without repeating earlier text."
		}

		res, usedSlot, callErr := executeWithCandidateFallback(ctx, candidates, req.Sovereignty, "RunSpecialistPrompt", func(attemptCtx context.Context, slot *byok.NormalizedModel) (*ReviewCallResult, error) {
			return RunTextReviewCall(attemptCtx, TextReviewCallParams{
				BaseReviewCallParams: BaseReviewCallParams{
					Slot:                 slot,
					System:               systemPrompt,
					History:              turnHistory,
					User:                 currentUser,
					RunName:              "scandrix-specialist-review",
					OrganizationID:       req.WorkspaceID.String(),
					Sovereignty:          req.Sovereignty,
					DefaultModelOverride: slot.Model,
				},
			})
		})
		if callErr != nil {
			if accumulated.Len() > 0 {
				return accumulated.String(), totalUsage, finalModelName, nil
			}
			return "", tokens.TokenUsage{}, "", fmt.Errorf("specialist llm invocation failed: %w", callErr)
		}
		if res == nil {
			if accumulated.Len() > 0 {
				return accumulated.String(), totalUsage, finalModelName, nil
			}
			return "", tokens.TokenUsage{}, "", fmt.Errorf("specialist llm returned empty result")
		}

		totalUsage.InputTokens += res.Usage.InputTokens
		totalUsage.OutputTokens += res.Usage.OutputTokens
		totalUsage.TotalTokens += res.Usage.TotalTokens
		totalUsage.OutputReasoningTokens += res.Usage.OutputReasoningTokens
		accumulated.WriteString(res.Text)

		finalModelName = res.SlotUsed.Model
		if finalModelName == "" {
			finalModelName = res.Identity.Model
		}
		if finalModelName == "" && usedSlot != nil {
			finalModelName = usedSlot.Model
		}

		if res.FinishReason != "length" && res.FinishReason != "max_tokens" {
			break
		}
	}

	return accumulated.String(), totalUsage, finalModelName, nil
}
