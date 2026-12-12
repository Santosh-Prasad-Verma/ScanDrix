// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package llm

import (
	"context"
	"fmt"
	"strings"

	"github.com/scandrix/backend/internal/llm/agentloop"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/llm/routing"
)

// LLMRequest encapsulates the input parameters for invoking an LLM call.
type LLMRequest struct {
	// Pre-resolved slot — caller already routed task -> slot
	ByokConfig *byok.NormalizedModel
	// OR route here: org's stored BYOK config + task
	Config *byok.BYOKConfig
	Task   byok.LlmTask
	Ctx    *routing.RequestContext

	// Prompts
	System   string
	User     string
	Messages []kernel.ChatMessage

	// Structured output
	Schema map[string]any
	Target any // Target pointer to deserialize JSON into

	// Agent loop mode
	Tools        []kernel.ToolDefinition
	ToolExecutor func(ctx context.Context, call agentloop.ToolCall) (agentloop.ToolResult, error)
	MaxSteps     int

	// Tuning overrides
	Temperature     *float64
	MaxOutputTokens int
	ReasoningEffort kernel.ReasoningEffort
	OrganizationID  string
}

// LLMResult represents the outcome of an LLM call.
type LLMResult struct {
	Text      string
	ToolCalls []kernel.ToolCall
	Usage     kernel.TokenUsage
	Raw       any
	SlotUsed  byok.NormalizedModel
}

// ResolveSlot determines the active slot: explicit slot wins, then task routing, then system managed default.
func ResolveSlot(req LLMRequest) *byok.NormalizedModel {
	if req.ByokConfig != nil {
		return req.ByokConfig
	}
	if req.Config != nil && req.Task != "" {
		overrideID := ""
		overrideName := ""
		if req.Ctx != nil {
			overrideID = req.Ctx.OverrideModelID
			overrideName = req.Ctx.OverrideModelName
		}
		slot, _, _ := byok.ResolveTaskSlot(req.Config, req.Task, overrideID, overrideName)
		if slot != nil {
			return slot
		}
	}
	// System managed fallback from environment variables
	res := byok.ResolveManagedSlot("", byok.ByokModelOptions{})
	if res != nil {
		return res.SlotFromResolution()
	}
	return nil
}

var defaultEngine = NewEngine()

func resolveAttemptSlots(req LLMRequest) []*byok.NormalizedModel {
	var attempts []*byok.NormalizedModel
	seen := make(map[string]struct{})
	add := func(slot *byok.NormalizedModel) {
		if !IsBYOKSlotConfigured(slot) {
			return
		}
		k := strings.ToLower(string(slot.Provider) + "|" + strings.TrimRight(slot.BaseURL, "/") + "|" + slot.Model + "|" + byok.CredentialFingerprint(slot.APIKey))
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		copySlot := *slot
		if req.Temperature != nil {
			copySlot.Temperature = req.Temperature
		}
		if req.MaxOutputTokens > 0 {
			copySlot.MaxOutputTokens = req.MaxOutputTokens
		}
		if req.ReasoningEffort != "" {
			copySlot.ReasoningEffort = string(req.ReasoningEffort)
		}
		attempts = append(attempts, &copySlot)
	}

	customerPinned := req.ByokConfig != nil || req.Config != nil
	if customerPinned {
		slot := ResolveSlot(req)
		addPinned := func(s *byok.NormalizedModel) {
			if s == nil {
				return
			}
			// Explicit customer/test registered providers (e.g. mock_test_provider or ADC slots without API key)
			// must still be accepted if registered in kernel.DefaultRegistry with a non-empty Model.
			if IsBYOKSlotConfigured(s) || (strings.TrimSpace(s.Model) != "" && kernel.DefaultRegistry.Has(string(s.Provider))) {
				k := strings.ToLower(string(s.Provider) + "|" + strings.TrimRight(s.BaseURL, "/") + "|" + s.Model + "|" + byok.CredentialFingerprint(s.APIKey))
				if _, ok := seen[k]; ok {
					return
				}
				seen[k] = struct{}{}
				copySlot := *s
				if req.Temperature != nil {
					copySlot.Temperature = req.Temperature
				}
				if req.MaxOutputTokens > 0 {
					copySlot.MaxOutputTokens = req.MaxOutputTokens
				}
				if req.ReasoningEffort != "" {
					copySlot.ReasoningEffort = string(req.ReasoningEffort)
				}
				attempts = append(attempts, &copySlot)
			}
		}
		addPinned(slot)
		if slot != nil && slot.Fallback != nil {
			addPinned(slot.Fallback.FallbackToSlot())
		}
		return attempts
	}

	// Managed env path: try full code-review failover chain (Mistral keys -> Gemini keys -> Groq keys -> backups)
	keys := byok.LoadEnvProviderKeys(byok.EnvProviderKeys{})
	if req.Task == byok.TaskConversation {
		for _, c := range byok.BuildChatCandidateChain(keys, "") {
			add(c)
		}
	} else {
		for _, c := range byok.BuildManagedCandidateChain(keys, "", true) {
			add(c)
		}
	}
	add(ResolveSlot(req))
	return attempts
}

// Run is the unified entrypoint for executing all LLM operations in ScanDrix.
func Run(ctx context.Context, req LLMRequest) (*LLMResult, error) {
	attempts := resolveAttemptSlots(req)
	if len(attempts) == 0 {
		return nil, fmt.Errorf("no AI model slot could be resolved: configure BYOK credentials or set environment API keys")
	}

	// 1. Agent-loop execution mode with step-level context preservation across failover
	if req.ToolExecutor != nil && len(req.Tools) > 0 {
		initialMessages := make([]map[string]any, 0, len(req.Messages)+2)
		if req.System != "" {
			initialMessages = append(initialMessages, map[string]any{
				"role":    "system",
				"content": req.System,
			})
		}
		for _, m := range req.Messages {
			initialMessages = append(initialMessages, map[string]any{
				"role":    m.Role,
				"content": m.Content,
			})
		}
		if req.User != "" {
			initialMessages = append(initialMessages, map[string]any{
				"role":    "user",
				"content": req.User,
			})
		}

		maxSteps := req.MaxSteps
		if maxSteps <= 0 {
			maxSteps = 10
		}

		loopRes, usedSlot, err := defaultEngine.RunLoopWithCandidates(ctx, attempts, initialMessages, req.Tools, req.ToolExecutor, maxSteps, nil)
		if err != nil {
			return nil, err
		}
		var outSlot byok.NormalizedModel
		if usedSlot != nil {
			outSlot = *usedSlot
		}
		return &LLMResult{
			Text:     loopRes.FinalAnswer,
			SlotUsed: outSlot,
		}, nil
	}

	// Build conversation messages for one-shot call
	baseMsgs := make([]kernel.ChatMessage, 0, len(req.Messages)+2)
	if req.System != "" {
		baseMsgs = append(baseMsgs, kernel.ChatMessage{
			Role:    "system",
			Content: req.System,
		})
	}
	baseMsgs = append(baseMsgs, req.Messages...)
	if req.User != "" {
		baseMsgs = append(baseMsgs, kernel.ChatMessage{
			Role:    "user",
			Content: req.User,
		})
	}

	// 2. Structured review call mode
	if req.Schema != nil {
		res, usedSlot, callErr := executeWithCandidateFallback(ctx, attempts, nil, "llm.Run.Structured", func(attemptCtx context.Context, slot *byok.NormalizedModel) (*kernel.ExecutionResult, error) {
			callRes, err := defaultEngine.RunStructured(attemptCtx, *slot, baseMsgs, req.Schema, req.Target)
			if err != nil && IsRetryableForReissue(err) {
				backoff := JitteredBackoff(1, RetryBaseDelayMs, RetryMaxDelayMs)
				if sleepErr := SleepContext(attemptCtx, backoff); sleepErr == nil {
					callRes, err = defaultEngine.RunStructured(attemptCtx, *slot, baseMsgs, req.Schema, req.Target)
				}
			}
			if err != nil {
				return nil, AttachAttemptedSlot(err, slot.Model, string(slot.Provider))
			}
			return callRes, nil
		})
		if callErr != nil {
			return nil, callErr
		}
		var outSlot byok.NormalizedModel
		if usedSlot != nil {
			outSlot = *usedSlot
		}
		return &LLMResult{
			Text:      res.Text,
			ToolCalls: res.ToolCalls,
			Usage:     res.Usage,
			Raw:       res.Raw,
			SlotUsed:  outSlot,
		}, nil
	}

	// 3. Plain text review call mode with automatic mid-output continuation
	var accumulated strings.Builder
	var lastRes *kernel.ExecutionResult
	var finalSlot *byok.NormalizedModel
	var totalUsage kernel.TokenUsage

	for hop := 0; hop < 3; hop++ {
		msgs := make([]kernel.ChatMessage, len(baseMsgs), len(baseMsgs)+2)
		copy(msgs, baseMsgs)
		if accumulated.Len() > 0 {
			msgs = append(msgs,
				kernel.ChatMessage{Role: "assistant", Content: accumulated.String()},
				kernel.ChatMessage{Role: "user", Content: "Continue directly from where you stopped without repeating anything above."},
			)
		}

		res, usedSlot, callErr := executeWithCandidateFallback(ctx, attempts, nil, "llm.Run.Text", func(attemptCtx context.Context, slot *byok.NormalizedModel) (*kernel.ExecutionResult, error) {
			callRes, err := defaultEngine.RunText(attemptCtx, *slot, msgs)
			if err != nil && IsRetryableForReissue(err) {
				backoff := JitteredBackoff(1, RetryBaseDelayMs, RetryMaxDelayMs)
				if sleepErr := SleepContext(attemptCtx, backoff); sleepErr == nil {
					callRes, err = defaultEngine.RunText(attemptCtx, *slot, msgs)
				}
			}
			if err != nil {
				return nil, AttachAttemptedSlot(err, slot.Model, string(slot.Provider))
			}
			return callRes, nil
		})
		if callErr != nil {
			if accumulated.Len() > 0 && finalSlot != nil {
				return &LLMResult{
					Text:     accumulated.String(),
					Usage:    totalUsage,
					Raw:      lastRes.Raw,
					SlotUsed: *finalSlot,
				}, nil
			}
			return nil, callErr
		}

		lastRes = res
		finalSlot = usedSlot
		totalUsage.InputTokens += res.Usage.InputTokens
		totalUsage.OutputTokens += res.Usage.OutputTokens
		totalUsage.TotalTokens += res.Usage.TotalTokens
		totalUsage.ReasoningTokens += res.Usage.ReasoningTokens
		accumulated.WriteString(res.Text)

		if res.FinishReason != "length" && res.FinishReason != "max_tokens" {
			break
		}
	}

	var outSlot byok.NormalizedModel
	if finalSlot != nil {
		outSlot = *finalSlot
	}
	var rawResp any
	var toolCalls []kernel.ToolCall
	if lastRes != nil {
		rawResp = lastRes.Raw
		toolCalls = lastRes.ToolCalls
	}
	return &LLMResult{
		Text:      accumulated.String(),
		ToolCalls: toolCalls,
		Usage:     totalUsage,
		Raw:       rawResp,
		SlotUsed:  outSlot,
	}, nil
}
