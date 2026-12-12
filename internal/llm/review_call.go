package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/invocation"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/llm/structured"
	"github.com/scandrix/backend/internal/llm/systemcache"
	"github.com/scandrix/backend/internal/llm/tokens"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	DefaultReviewCallTimeout = 90 * time.Second
	MaxTransientRetries      = 1 // D-00c latency guard: single re-issue on transient blip
)

// BaseReviewCallParams holds shared inputs for review LLM calls.
type BaseReviewCallParams struct {
	Slot                 *byok.NormalizedModel
	System               string
	User                 string
	History              []kernel.ChatMessage
	RunName              string
	OrganizationID       string
	Timeout              time.Duration
	DefaultModelOverride string
	Temperature          *float64
	MaxOutputTokens      int
	ProviderOptions      map[string]any
	Sovereignty          *SovereigntyPolicy
}

// StructuredReviewCallParams extends BaseReviewCallParams for schema-enforced output.
type StructuredReviewCallParams struct {
	BaseReviewCallParams
	Schema map[string]any
	Target any // Pointer to destination struct for deserialization
}

// TextReviewCallParams specifies plain text generation parameters.
type TextReviewCallParams struct {
	BaseReviewCallParams
}

// ReviewCallResult represents the outcome of a structured or text review call.
type ReviewCallResult struct {
	Text         string
	FinishReason string
	Usage        tokens.TokenUsage
	Raw          any
	Identity     invocation.ModelIdentity
	SlotUsed     byok.NormalizedModel
}

// RunStructuredReviewCall executes a structured LLM call with schema enforcement,
// automatic JSON repair, and transient-error retry.
func RunStructuredReviewCall(ctx context.Context, params StructuredReviewCallParams) (*ReviewCallResult, error) {
	if params.Target == nil {
		return nil, errors.New("target pointer must not be nil for structured review call")
	}

	timeout := params.Timeout
	if timeout <= 0 {
		timeout = DefaultReviewCallTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	inv := invocation.ResolveModelConfig(params.Slot, invocation.ResolveModelInvocationOptions{
		RunName:              params.RunName,
		DefaultModelOverride: params.DefaultModelOverride,
	})

	var slot byok.NormalizedModel
	if inv.Slot != nil {
		slot = *inv.Slot
	} else {
		res := byok.ResolveManagedSlot(params.DefaultModelOverride, byok.ByokModelOptions{})
		managed := res.SlotFromResolution()
		if managed == nil {
			return nil, errors.New("no active model slot or managed environment configuration available")
		}
		slot = *managed
	}

	if err := EnforceSovereigntyPolicy(&slot, params.Sovereignty); err != nil {
		return nil, err
	}

	providerID := string(slot.Provider)
	if !kernel.DefaultRegistry.Has(providerID) {
		return nil, fmt.Errorf("provider %q not registered", providerID)
	}
	module, _ := kernel.DefaultRegistry.Get(providerID)

	traits := module.ReasoningTraits(slot)
	plan := structured.ResolveStructuredPlan(
		providerID,
		slot.Model,
		traits.ThinksByDefault || traits.CanDisableThinking,
		traits.ThinksByDefault,
		traits.RejectsThinkingWhenToolsForced,
	)

	// Build messages
	systemPrompt := params.System
	var schemaBytes []byte
	if params.Schema != nil {
		schemaBytes, _ = json.MarshalIndent(params.Schema, "", "  ")
	}

	if plan == structured.PlanRerouteJSON && len(schemaBytes) > 0 {
		systemPrompt = structured.FormatPromptWithSchema(systemPrompt, string(schemaBytes))
	}

	messages := make([]kernel.ChatMessage, 0, len(params.History)+2)
	if strings.TrimSpace(systemPrompt) != "" {
		messages = append(messages, kernel.ChatMessage{
			Role:    "system",
			Content: systemPrompt,
		})
	}
	for _, h := range params.History {
		if strings.TrimSpace(h.Role) == "" || strings.EqualFold(h.Role, "system") {
			continue
		}
		messages = append(messages, h)
	}
	if strings.TrimSpace(params.User) != "" {
		messages = append(messages, kernel.ChatMessage{
			Role:    "user",
			Content: params.User,
		})
	}

	// Execution request
	execReq := kernel.ExecutionRequest{
		Messages:    messages,
		Temperature: inv.CallOptions.Temperature,
		MaxTokens:       inv.CallOptions.MaxOutputTokens,
		ZeroRetention:   params.Sovereignty != nil && params.Sovereignty.ZeroDiffRetention,
		SystemCacheHint: systemcache.SystemCacheControl(systemcache.SystemCacheControlInput{
			Provider: providerID,
			Model:    slot.Model,
		}) != nil,
	}
	if params.Temperature != nil {
		execReq.Temperature = params.Temperature
	}
	if params.MaxOutputTokens > 0 {
		execReq.MaxTokens = params.MaxOutputTokens
	}
	if plan == structured.PlanAsIs && params.Schema != nil {
		if structured.MayUseJSONSchema(providerID, slot.Model, slot.BaseURL) {
			execReq.ResponseSchema = params.Schema
		} else {
			// Proactively downgrade to prompt-injected JSON mode if previously marked unsupported
			systemPrompt = structured.FormatPromptWithSchema(systemPrompt, string(schemaBytes))
			if len(messages) > 0 && messages[0].Role == "system" {
				messages[0].Content = systemPrompt
			}
		}
	}

	// Single re-issue loop on transient network/5xx blips or schema unsupported errors
	var lastErr error
	for attempt := 1; attempt <= 1+MaxTransientRetries; attempt++ {
		if attempt > 1 {
			backoff := JitteredBackoff(attempt, RetryBaseDelayMs, RetryMaxDelayMs)
			slog.Info("re-issuing structured review call after transient failure", "attempt", attempt, "backoff", backoff)
			if err := SleepContext(callCtx, backoff); err != nil {
				return nil, err
			}
		}

		res, err := executeAndInstrumentLLM(callCtx, module, slot, execReq, params.RunName, params.OrganizationID)
		if err != nil {
			lastErr = err
			// Check if upstream provider rejected response_format json_schema
			if execReq.ResponseSchema != nil && structured.IsJSONSchemaUnsupportedError(err) {
				slog.Warn("provider rejected json_schema; caching and re-issuing in prompt-injected mode", "provider", providerID, "model", slot.Model)
				structured.MarkJSONSchemaUnsupported(providerID, slot.Model, slot.BaseURL)
				execReq.ResponseSchema = nil
				systemPrompt = structured.FormatPromptWithSchema(systemPrompt, string(schemaBytes))
				if len(messages) > 0 && messages[0].Role == "system" {
					messages[0].Content = systemPrompt
				}
				continue
			}
			if IsRetryableForReissue(err) {
				continue
			}
			return nil, err
		}

		// Extract & parse JSON
		rawText := res.Text
		extracted := structured.ExtractJSONFromText(rawText)
		if extracted == "" {
			extracted = rawText
		}

		if err := json.Unmarshal([]byte(extracted), params.Target); err != nil {
			lastErr = fmt.Errorf("structured schema parse failure: %w (raw output snippet: %s)", err, truncateSnippet(rawText, 160))
			// If first attempt failed JSON parsing, try one more time if within budget
			continue
		}

		usageId := invocation.AgentModelIdentity(inv.Slot)
		usageId.Model = inv.ModelName

		return &ReviewCallResult{
			Text:         rawText,
			FinishReason: res.FinishReason,
			Usage: tokens.TokenUsage{
				InputTokens:           res.Usage.InputTokens,
				OutputTokens:          res.Usage.OutputTokens,
				TotalTokens:           res.Usage.TotalTokens,
				OutputReasoningTokens: res.Usage.ReasoningTokens,
				Model:                 inv.ModelName,
				RunName:               params.RunName,
			},
			Raw:      res.Raw,
			Identity: usageId,
			SlotUsed: slot,
		}, nil
	}

	return nil, fmt.Errorf("structured review call failed after retries: %w", lastErr)
}

// RunTextReviewCall executes a plain text generation call without schema constraints.
func RunTextReviewCall(ctx context.Context, params TextReviewCallParams) (*ReviewCallResult, error) {
	timeout := params.Timeout
	if timeout <= 0 {
		timeout = DefaultReviewCallTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	inv := invocation.ResolveModelConfig(params.Slot, invocation.ResolveModelInvocationOptions{
		RunName:              params.RunName,
		DefaultModelOverride: params.DefaultModelOverride,
	})

	var slot byok.NormalizedModel
	if inv.Slot != nil {
		slot = *inv.Slot
	} else {
		res := byok.ResolveManagedSlot(params.DefaultModelOverride, byok.ByokModelOptions{})
		managed := res.SlotFromResolution()
		if managed == nil {
			return nil, errors.New("no active model slot or managed environment configuration available")
		}
		slot = *managed
	}

	if err := EnforceSovereigntyPolicy(&slot, params.Sovereignty); err != nil {
		return nil, err
	}

	providerID := string(slot.Provider)
	if !kernel.DefaultRegistry.Has(providerID) {
		return nil, fmt.Errorf("provider %q not registered", providerID)
	}
	module, _ := kernel.DefaultRegistry.Get(providerID)

	messages := make([]kernel.ChatMessage, 0, len(params.History)+2)
	if strings.TrimSpace(params.System) != "" {
		messages = append(messages, kernel.ChatMessage{
			Role:    "system",
			Content: params.System,
		})
	}
	for _, h := range params.History {
		if strings.TrimSpace(h.Role) == "" || strings.EqualFold(h.Role, "system") {
			continue
		}
		messages = append(messages, h)
	}
	if strings.TrimSpace(params.User) != "" {
		messages = append(messages, kernel.ChatMessage{
			Role:    "user",
			Content: params.User,
		})
	}

	execReq := kernel.ExecutionRequest{
		Messages:      messages,
		Temperature:   inv.CallOptions.Temperature,
		MaxTokens:     inv.CallOptions.MaxOutputTokens,
		ZeroRetention: params.Sovereignty != nil && params.Sovereignty.ZeroDiffRetention,
	}
	if params.Temperature != nil {
		execReq.Temperature = params.Temperature
	}
	if params.MaxOutputTokens > 0 {
		execReq.MaxTokens = params.MaxOutputTokens
	}

	res, err := executeAndInstrumentLLM(callCtx, module, slot, execReq, params.RunName, params.OrganizationID)
	if err != nil {
		return nil, err
	}

	usageId := invocation.AgentModelIdentity(inv.Slot)
	usageId.Model = inv.ModelName

	return &ReviewCallResult{
		Text:         res.Text,
		FinishReason: res.FinishReason,
		Usage: tokens.TokenUsage{
			InputTokens:           res.Usage.InputTokens,
			OutputTokens:          res.Usage.OutputTokens,
			TotalTokens:           res.Usage.TotalTokens,
			OutputReasoningTokens: res.Usage.ReasoningTokens,
			Model:                 inv.ModelName,
			RunName:               params.RunName,
		},
		Raw:      res.Raw,
		Identity: usageId,
		SlotUsed: slot,
	}, nil
}

func truncateSnippet(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

var (
	llmPricingOnce     sync.Once
	llmPricingResolver *pricing.PricingResolver
)

func getLLMPricingResolver() *pricing.PricingResolver {
	llmPricingOnce.Do(func() {
		llmPricingResolver = pricing.NewPricingResolver(pricing.NewTokenPricingCatalog(pricing.WithOnlineFetching(false)))
	})
	return llmPricingResolver
}

func estimateCallCostUSD(ctx context.Context, model string, inToks, outToks int) (float64, bool) {
	if strings.TrimSpace(model) == "" || (inToks <= 0 && outToks <= 0) {
		return 0, false
	}
	resolved := getLLMPricingResolver().Resolve(ctx, model, nil)
	if !resolved.Priced {
		return 0, false
	}
	cb := pricing.BucketCost(pricing.TierUsage{
		Input:  int64(inToks),
		Output: int64(outToks),
	}, resolved.Rates, 0)
	return cb.Total, cb.Total > 0
}

func scrubMessagesSecrets(msgs []kernel.ChatMessage) []kernel.ChatMessage {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]kernel.ChatMessage, len(msgs))
	for i, m := range msgs {
		out[i] = m
		if m.Content != "" {
			out[i].Content = RedactSecrets(m.Content)
		}
		if len(m.ToolCalls) > 0 {
			out[i].ToolCalls = make([]kernel.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				out[i].ToolCalls[j] = tc
				if tc.Arguments != "" {
					out[i].ToolCalls[j].Arguments = RedactSecrets(tc.Arguments)
				}
			}
		}
	}
	return out
}

func executeAndInstrumentLLM(
	ctx context.Context,
	module kernel.ProviderModule,
	slot byok.NormalizedModel,
	execReq kernel.ExecutionRequest,
	runName, orgID string,
) (*kernel.ExecutionResult, error) {
	// Pre-LLM DLP gate: redact secret shapes across every message and tool call before egress.
	execReq.Messages = scrubMessagesSecrets(execReq.Messages)
	providerID := string(slot.Provider)
	spanAttrs := map[string]any{
		observability.GenAIProviderName:  providerID,
		observability.GenAISystem:        providerID,
		observability.GenAIOperationName: observability.OperationChat,
		observability.GenAIRequestModel:  slot.Model,
	}
	if execReq.Temperature != nil {
		spanAttrs[observability.GenAIRequestTemperature] = *execReq.Temperature
	}
	if execReq.MaxTokens > 0 {
		spanAttrs[observability.GenAIRequestMaxTokens] = execReq.MaxTokens
	}
	if strings.TrimSpace(runName) != "" {
		spanAttrs[observability.GenAIRunName] = runName
		spanAttrs[observability.GenAIAgentName] = runName
	}
	if strings.TrimSpace(orgID) != "" {
		spanAttrs[observability.OrganizationID] = orgID
	}
	for k, v := range observability.BaggageFromContext(ctx) {
		switch k {
		case "workspace_id", observability.WorkspaceID:
			if _, exists := spanAttrs[observability.WorkspaceID]; !exists && v != "" {
				spanAttrs[observability.WorkspaceID] = v
			}
		case "organization_id", observability.OrganizationID:
			if _, exists := spanAttrs[observability.OrganizationID]; !exists && v != "" {
				spanAttrs[observability.OrganizationID] = v
			}
		case "review_id", "conversation_id", observability.GenAIConversationID:
			if _, exists := spanAttrs[observability.GenAIConversationID]; !exists && v != "" {
				spanAttrs[observability.GenAIConversationID] = v
			}
		}
	}

	spanCtx, span := observability.GetGlobalTracer().Start(
		ctx,
		"gen_ai.chat "+slot.Model,
		observability.WithSpanKind(observability.SpanKindClient),
		observability.WithAttributes(spanAttrs),
	)
	startedAt := time.Now()

	res, err := module.Execute(spanCtx, slot, execReq)
	latency := time.Since(startedAt)

	obs := telemetry.GetObservabilityService()
	if err != nil {
		classified := ClassifyLLMError(err, 0, providerID)
		span.SetAttribute(observability.ErrorType, string(classified.Category))
		span.RecordError(err)
		span.SetStatus(observability.StatusError, err.Error())
		span.End()
		obs.RecordLLMUsage(providerID, slot.Model, 0, 0, latency)
		return res, err
	}

	var inToks, outToks, totalToks, reasonToks int
	var finishReason string
	if res != nil {
		inToks = res.Usage.InputTokens
		outToks = res.Usage.OutputTokens
		totalToks = res.Usage.TotalTokens
		reasonToks = res.Usage.ReasoningTokens
		finishReason = strings.TrimSpace(res.FinishReason)
	}
	endAttrs := map[string]any{
		observability.GenAIResponseModel:        slot.Model,
		observability.GenAIUsageInputTokens:     inToks,
		observability.GenAIUsageOutputTokens:    outToks,
		observability.GenAIUsageTotalTokens:     totalToks,
		observability.GenAIUsageReasoningTokens: reasonToks,
	}
	if finishReason != "" {
		endAttrs[observability.GenAIResponseFinishReasons] = []string{finishReason}
	}
	if costUSD, ok := estimateCallCostUSD(spanCtx, slot.Model, inToks, outToks); ok {
		endAttrs[observability.GenAIUsageCostUSD] = costUSD
	}
	span.SetAttributes(endAttrs)
	span.SetStatus(observability.StatusOK, "")
	span.End()

	obs.RecordLLMUsage(providerID, slot.Model, inToks, outToks, latency)
	return res, nil
}
