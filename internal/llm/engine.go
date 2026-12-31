// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	"github.com/scandrix/backend/internal/llm/agentloop"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/contextwin"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/llm/structured"
	"github.com/scandrix/backend/internal/telemetry"
)

// Engine is the unified production AI orchestration engine for ScanDrix.
type Engine struct {
	registry        *kernel.ProviderRegistry
	mu              sync.RWMutex
	limiters        map[string]*byok.BYOKConcurrencyLimiter
	breakerRegistry *ProviderBreakerRegistry
}

// NewEngine constructs a production Engine instance.
func NewEngine() *Engine {
	return &Engine{
		registry:        kernel.DefaultRegistry,
		limiters:        make(map[string]*byok.BYOKConcurrencyLimiter),
		breakerRegistry: NewProviderBreakerRegistry(5, 60*time.Second),
	}
}

// CallOption configures execution options.
type CallOption func(*kernel.ExecutionRequest)

// WithTemperature sets the temperature for sampling.
func WithTemperature(temp float64) CallOption {
	return func(r *kernel.ExecutionRequest) {
		r.Temperature = &temp
	}
}

// WithMaxTokens sets the maximum generation tokens.
func WithMaxTokens(max int) CallOption {
	return func(r *kernel.ExecutionRequest) {
		r.MaxTokens = max
	}
}

// WithReasoningEffort sets canonical reasoning effort.
func WithReasoningEffort(effort kernel.ReasoningEffort) CallOption {
	return func(r *kernel.ExecutionRequest) {
		r.ReasoningEffort = effort
	}
}

// WithSystemCacheHint toggles prompt caching for the system prompt.
func WithSystemCacheHint(enable bool) CallOption {
	return func(r *kernel.ExecutionRequest) {
		r.SystemCacheHint = enable
	}
}

// WithZeroRetention toggles provider zero-data-retention hints for the request.
func WithZeroRetention(enable bool) CallOption {
	return func(r *kernel.ExecutionRequest) {
		r.ZeroRetention = enable
	}
}

// RunText executes a text generation request through the designated provider slot.
func (e *Engine) RunText(ctx context.Context, slot byok.NormalizedModel, msgs []kernel.ChatMessage, opts ...CallOption) (*kernel.ExecutionResult, error) {
	return e.executeSlot(ctx, slot, msgs, nil, nil, opts...)
}

// RunStructured executes a structured JSON generation request, repairing invalid output deterministically.
func (e *Engine) RunStructured(ctx context.Context, slot byok.NormalizedModel, msgs []kernel.ChatMessage, schema map[string]any, target any, opts ...CallOption) (*kernel.ExecutionResult, error) {
	// Preflight context checks
	var sysPrompt, userPrompt string
	for _, m := range msgs {
		if m.Role == "system" {
			sysPrompt += m.Content + "\n"
		} else {
			userPrompt += m.Content + "\n"
		}
	}

	maxTokens := slot.MaxInputTokens
	if maxTokens <= 0 {
		maxTokens = 128000
	}
	if err := contextwin.AssertPromptFitsInContext(sysPrompt, userPrompt, maxTokens, slot.Model); err != nil {
		return nil, fmt.Errorf("context window preflight failed: %w", err)
	}

	strictWireSchema := structured.ToStrictWireSchema(schema)
	schemaBytes, _ := json.Marshal(strictWireSchema)

	// Format system prompt with schema guidelines as defense-in-depth
	msgsCopy := make([]kernel.ChatMessage, len(msgs))
	copy(msgsCopy, msgs)
	if len(msgsCopy) > 0 && msgsCopy[0].Role == "system" {
		msgsCopy[0].Content = structured.FormatPromptWithSchema(msgsCopy[0].Content, string(schemaBytes))
	}

	res, err := e.executeSlot(ctx, slot, msgsCopy, strictWireSchema, nil, opts...)
	if err != nil {
		return nil, err
	}

	// Deterministic JSON extraction and repair
	cleanJSON := structured.ExtractJSONFromText(res.Text)
	if err := json.Unmarshal([]byte(cleanJSON), target); err != nil {
		// Attempt repair pass
		repaired := structured.RepairJSONText(cleanJSON)
		if retryErr := json.Unmarshal([]byte(repaired), target); retryErr != nil {
			return nil, fmt.Errorf("failed to parse structured response after repair: %w (raw: %s)", err, res.Text)
		}
		res.Text = repaired
	} else {
		res.Text = cleanJSON
	}

	return res, nil
}

// LoopFailoverControl tracks whether agent tool actions have made failover unsafe.
type LoopFailoverControl struct {
	unsafe bool
}

func (c *LoopFailoverControl) MarkUnsafeToRetry() {
	c.unsafe = true
}

func (c *LoopFailoverControl) CanAttemptFallback() bool {
	return !c.unsafe
}

func historyToChatMessages(history []map[string]any) []kernel.ChatMessage {
	chatMsgs := make([]kernel.ChatMessage, 0, len(history))
	for _, m := range history {
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		name, _ := m["name"].(string)
		toolCallID, _ := m["tool_call_id"].(string)

		if role == "tool" {
			if rawResults, ok := m["tool_results"].([]agentloop.ToolResult); ok && len(rawResults) > 0 {
				for _, tr := range rawResults {
					chatMsgs = append(chatMsgs, kernel.ChatMessage{
						Role:       "tool",
						ToolCallID: tr.ToolCallID,
						Content:    tr.Content,
					})
				}
				continue
			}
		}

		msg := kernel.ChatMessage{
			Role:       role,
			Content:    content,
			Name:       name,
			ToolCallID: toolCallID,
		}
		if rawCalls, ok := m["tool_calls"].([]agentloop.ToolCall); ok && len(rawCalls) > 0 {
			for _, tc := range rawCalls {
				msg.ToolCalls = append(msg.ToolCalls, kernel.ToolCall{
					ID:        tc.ID,
					Name:      tc.ToolName,
					Arguments: tc.Arguments,
				})
			}
		}
		chatMsgs = append(chatMsgs, msg)
	}
	return chatMsgs
}

// RunLoop executes an agentic multi-turn loop with tools on a single slot.
func (e *Engine) RunLoop(
	ctx context.Context,
	slot byok.NormalizedModel,
	initialMessages []map[string]any,
	tools []kernel.ToolDefinition,
	toolExecutor func(ctx context.Context, call agentloop.ToolCall) (agentloop.ToolResult, error),
	maxSteps int,
	opts ...CallOption,
) (*agentloop.AgentLoopResult, error) {
	res, _, err := e.RunLoopWithCandidates(ctx, []*byok.NormalizedModel{&slot}, initialMessages, tools, toolExecutor, maxSteps, nil, opts...)
	return res, err
}

// RunLoopWithCandidates executes an agentic multi-turn loop with automatic step-level
// failover across candidate keys/providers, preserving accumulated conversation history
// and tool results across provider transitions so work resumes seamlessly at the failed step.
func (e *Engine) RunLoopWithCandidates(
	ctx context.Context,
	candidates []*byok.NormalizedModel,
	initialMessages []map[string]any,
	tools []kernel.ToolDefinition,
	toolExecutor func(ctx context.Context, call agentloop.ToolCall) (agentloop.ToolResult, error),
	maxSteps int,
	policy *SovereigntyPolicy,
	opts ...CallOption,
) (*agentloop.AgentLoopResult, *byok.NormalizedModel, error) {
	eligible, sovErr := filterCandidatesBySovereignty(candidates, policy)
	if sovErr != nil {
		return nil, nil, sovErr
	}
	if len(eligible) == 0 {
		return nil, nil, fmt.Errorf("no eligible LLM candidates provided for agent loop")
	}

	var mu sync.Mutex
	var lastUsedSlot *byok.NormalizedModel
	control := &LoopFailoverControl{}

	runner := func(c context.Context, stepNum int, history []map[string]any) (*agentloop.StepEvent, error) {
		chatMsgs := historyToChatMessages(history)
		stepRes, usedSlot, callErr := executeWithCandidateFallback(c, eligible, policy, fmt.Sprintf("RunLoop-step-%d", stepNum), func(attemptCtx context.Context, slot *byok.NormalizedModel) (*kernel.ExecutionResult, error) {
			req := kernel.ExecutionRequest{
				Messages:        chatMsgs,
				Tools:           tools,
				ToolChoice:      "auto",
				SystemCacheHint: true,
			}
			for _, opt := range opts {
				opt(&req)
			}
			res, err := e.executeSlot(attemptCtx, *slot, req.Messages, req.ResponseSchema, req.Tools, opts...)
			if err != nil {
				return nil, AttachAttemptedSlot(err, slot.Model, string(slot.Provider))
			}
			return res, nil
		})
		if callErr != nil {
			return nil, callErr
		}
		if usedSlot != nil {
			mu.Lock()
			slotCopy := *usedSlot
			lastUsedSlot = &slotCopy
			mu.Unlock()
		}

		event := &agentloop.StepEvent{
			StepNumber:   stepNum,
			TextContent:  stepRes.Text,
			FinishReason: stepRes.FinishReason,
			TokensUsed:   stepRes.Usage.TotalTokens,
		}
		for _, tc := range stepRes.ToolCalls {
			event.ToolCalls = append(event.ToolCalls, agentloop.ToolCall{
				ID:        tc.ID,
				ToolName:  tc.Name,
				Arguments: tc.Arguments,
			})
		}
		return event, nil
	}

	loopCfg := agentloop.LoadAgentLoopConfig()
	if maxSteps > 0 {
		const maxAllowedAgentSteps = 100
		if maxSteps > maxAllowedAgentSteps {
			maxSteps = maxAllowedAgentSteps
		}
		loopCfg.MaxSteps = maxSteps
	}
	loopParams := agentloop.AgentLoopParams{
		InitialMessages: initialMessages,
		Provider:        string(eligible[0].Provider),
		Model:           eligible[0].Model,
		Runner:          runner,
		Control:         control,
		Config:          loopCfg,
		Seams: agentloop.AgentLoopSeams{
			MaxSteps:     loopCfg.MaxSteps,
			ToolExecutor: toolExecutor,
			ShouldRetryStep: func(err error) bool {
				// executeWithCandidateFallback already cascaded across all healthy keys/providers;
				// only retry inside agentloop if all candidates failed transiently.
				classified := ClassifyLLMError(err, 0)
				return classified.Category == CategoryTransient
			},
		},
	}

	res, err := agentloop.RunAgentLoopCall(ctx, loopParams)
	mu.Lock()
	finalSlot := lastUsedSlot
	mu.Unlock()
	if finalSlot == nil {
		finalSlot = eligible[0]
	}
	return res, finalSlot, err
}

// resolveAgentToolChoice forces the single remaining tool when ForceFinalizePolicy
// narrows an agent turn down to its terminal submit tool, respecting provider wire formats
// and model traits (e.g. GLM models reject forced tool choice).
func resolveAgentToolChoice(slot byok.NormalizedModel, tools []kernel.ToolDefinition) any {
	if len(tools) != 1 || tools[0].Name == "" {
		return "auto"
	}
	traits := kernel.ResolveCompatibleReasoningTraits(slot.Model)
	if !traits.ForcedToolChoiceSupported {
		return "auto"
	}
	prov := strings.ToLower(string(slot.Provider))
	switch {
	case strings.Contains(prov, "anthropic"):
		return map[string]any{
			"type": "tool",
			"name": tools[0].Name,
		}
	case strings.Contains(prov, "gemini") || strings.Contains(prov, "google"):
		return map[string]any{
			"functionCallingConfig": map[string]any{
				"mode":                 "ANY",
				"allowedFunctionNames": []string{tools[0].Name},
			},
		}
	default:
		return map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": tools[0].Name,
			},
		}
	}
}

// BuildAgentRunner constructs an enterprise AgentRunner bound to a model slot.
func (e *Engine) BuildAgentRunner(slot byok.NormalizedModel) (contracts.AgentRunner, error) {
	return e.BuildAgentRunnerWithOptions(slot, false)
}

// BuildAgentRunnerWithOptions constructs an enterprise AgentRunner with optional zero-retention wire hints.
func (e *Engine) BuildAgentRunnerWithOptions(slot byok.NormalizedModel, zeroRetention bool) (contracts.AgentRunner, error) {
	mod, ok := e.registry.Get(string(slot.Provider))
	if !ok {
		return nil, fmt.Errorf("unknown provider %s", slot.Provider)
	}

	invoker := func(c context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
		var chatMsgs []kernel.ChatMessage
		if req.SystemPrompt != "" {
			chatMsgs = append(chatMsgs, kernel.ChatMessage{
				Role:    "system",
				Content: req.SystemPrompt,
			})
		}

		for _, m := range req.Messages {
			contentStr := ""
			if s, ok := m.Content.(string); ok {
				contentStr = s
			} else if b, err := json.Marshal(m.Content); err == nil {
				contentStr = string(b)
			}

			var toolCalls []kernel.ToolCall
			for _, tc := range m.ToolCalls {
				argStr := ""
				if s, ok := tc.Input.(string); ok {
					argStr = s
				} else if b, err := json.Marshal(tc.Input); err == nil {
					argStr = string(b)
				}
				toolCalls = append(toolCalls, kernel.ToolCall{
					ID:        tc.ID,
					Name:      tc.Name,
					Arguments: argStr,
				})
			}

			chatMsgs = append(chatMsgs, kernel.ChatMessage{
				Role:       string(m.Role),
				Content:    contentStr,
				ToolCallID: m.ToolCallID,
				Name:       m.Name,
				ToolCalls:  toolCalls,
			})
		}

		kReq := kernel.ExecutionRequest{
			Messages:        chatMsgs,
			Tools:           req.Tools,
			ToolChoice:      resolveAgentToolChoice(slot, req.Tools),
			SystemCacheHint: true,
			ZeroRetention:   zeroRetention,
			Temperature:     req.Temperature,
		}
		if req.MaxTokens != nil && *req.MaxTokens > 0 {
			kReq.MaxTokens = *req.MaxTokens
		} else if slot.MaxOutputTokens > 0 {
			kReq.MaxTokens = slot.MaxOutputTokens
		} else {
			kReq.MaxTokens = 4096
		}

		estimatedTokens := 0
		for _, m := range chatMsgs {
			estimatedTokens += len(m.Content) / 4
		}
		limiter := e.getLimiter(slot)
		if err := limiter.Acquire(c, estimatedTokens); err != nil {
			return nil, fmt.Errorf("rate limiter acquire error: %w", err)
		}
		actualTokens := 0
		defer func() {
			limiter.Release(estimatedTokens, actualTokens)
		}()

		breaker := e.breakerRegistry.GetOrCreate(slotBreakerKey(slot))
		if !breaker.Allow() {
			return nil, fmt.Errorf("%w for provider '%s'", ErrCircuitOpen, string(slot.Provider))
		}

		res, err := executeAndInstrumentLLM(c, mod, slot, kReq, "agent-turn", "")
		if err != nil {
			classified := ClassifyLLMError(err, 0, string(slot.Provider))
			if classified.Category == CategoryTransient {
				breaker.RecordFailure()
			}
			if classified.Category == CategoryRateLimit {
				cooldown := 30 * time.Second
				if slot.CooldownMs > 0 {
					cooldown = time.Duration(slot.CooldownMs) * time.Millisecond
				}
				limiter.ArmCooldown(cooldown)
			}
			return nil, err
		}
		breaker.RecordSuccess()
		actualTokens = res.Usage.TotalTokens

		var toolCalls []contracts.ToolCallRecord
		for _, tc := range res.ToolCalls {
			toolCalls = append(toolCalls, contracts.ToolCallRecord{
				ID:    tc.ID,
				Name:  tc.Name,
				Input: tc.Arguments,
			})
		}

		var usage *contracts.TokenUsage
		if res.Usage.TotalTokens > 0 {
			usage = &contracts.TokenUsage{
				InputTokens:     res.Usage.InputTokens,
				OutputTokens:    res.Usage.OutputTokens,
				ReasoningTokens: res.Usage.ReasoningTokens,
			}
		}

		return &runner.ModelTurnResult{
			Text:      res.Text,
			ToolCalls: toolCalls,
			Usage:     usage,
		}, nil
	}

	return runner.NewGoAgentRunner(invoker), nil
}

// RunAgentSpec executes an AgentSpec declaration using the enterprise AgentRunner.
func (e *Engine) RunAgentSpec(
	ctx context.Context,
	slot byok.NormalizedModel,
	spec contracts.AgentSpec,
	input contracts.AgentRunInput,
	toolCtx contracts.ToolContext,
) (*contracts.RunState, error) {
	agentRunner, err := e.BuildAgentRunner(slot)
	if err != nil {
		return nil, err
	}
	return agentRunner.Run(ctx, spec, input, toolCtx)
}

// RunWithFailover executes an operation with automatic fallback slot cascading.
func (e *Engine) RunWithFailover(
	ctx context.Context,
	slot byok.NormalizedModel,
	fallbackSlot *byok.NormalizedModel,
	fn func(s byok.NormalizedModel) (*kernel.ExecutionResult, error),
) (*kernel.ExecutionResult, error) {
	res, err := fn(slot)
	if err == nil {
		telemetry.GetMetrics().RecordLLMAttempt(string(slot.Provider), slot.Model, slot.UsedFallback, "ok")
		return res, nil
	}
	telemetry.GetMetrics().RecordLLMAttempt(string(slot.Provider), slot.Model, slot.UsedFallback, "error")

	if fallbackSlot == nil {
		return nil, AttachAttemptedSlot(err, slot.Model, string(slot.Provider))
	}

	fallbackCopy := *fallbackSlot
	fallbackCopy.UsedFallback = true
	res, fallbackErr := fn(fallbackCopy)
	if fallbackErr != nil {
		telemetry.GetMetrics().RecordLLMAttempt(string(fallbackCopy.Provider), fallbackCopy.Model, true, "error")
		stampedFallbackErr := AttachAttemptedSlot(fallbackErr, fallbackCopy.Model, string(fallbackCopy.Provider))
		return nil, fmt.Errorf("primary model failed (%v); fallback model also failed: %w", err, stampedFallbackErr)
	}
	telemetry.GetMetrics().RecordLLMAttempt(string(fallbackCopy.Provider), fallbackCopy.Model, true, "ok")

	return res, nil
}

func slotBreakerKey(slot byok.NormalizedModel) string {
	host := ""
	if slot.BaseURL != "" {
		if parsed, err := url.Parse(strings.TrimSpace(slot.BaseURL)); err == nil && parsed.Host != "" {
			host = strings.ToLower(parsed.Host)
		}
	}
	if host != "" {
		return string(slot.Provider) + "|" + host
	}
	return string(slot.Provider)
}

func (e *Engine) getLimiter(slot byok.NormalizedModel) *byok.BYOKConcurrencyLimiter {
	key := slot.CredentialID
	if key == "" {
		key = string(slot.Provider) + "|" + strings.TrimRight(slot.BaseURL, "/") + "|" + slot.Model + "|" + byok.CredentialFingerprint(slot.APIKey)
	}

	e.mu.RLock()
	lim, ok := e.limiters[key]
	e.mu.RUnlock()
	if ok {
		return lim
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if lim, ok = e.limiters[key]; ok {
		return lim
	}

	lim = byok.NewBYOKConcurrencyLimiter(
		slot.MaxConcurrentRequests,
		slot.RPM,
		slot.TPM,
		string(slot.Provider),
		slot.Model,
	)
	e.limiters[key] = lim
	return lim
}

func (e *Engine) executeSlot(
	ctx context.Context,
	slot byok.NormalizedModel,
	msgs []kernel.ChatMessage,
	schema map[string]any,
	tools []kernel.ToolDefinition,
	opts ...CallOption,
) (*kernel.ExecutionResult, error) {
	mod, ok := e.registry.Get(string(slot.Provider))
	if !ok {
		return nil, fmt.Errorf("provider module not found for %s", slot.Provider)
	}

	req := kernel.ExecutionRequest{
		Messages:        msgs,
		ResponseSchema:  schema,
		Tools:           tools,
		SystemCacheHint: true,
	}

	if slot.Temperature != nil {
		req.Temperature = slot.Temperature
	}
	if slot.MaxOutputTokens > 0 {
		req.MaxTokens = slot.MaxOutputTokens
	} else {
		req.MaxTokens = 4096
	}
	if slot.ReasoningEffort != "" {
		req.ReasoningEffort = kernel.ReasoningEffort(slot.ReasoningEffort)
	}

	for _, opt := range opts {
		opt(&req)
	}

	// Rate limiter gate
	var estimatedTokens int
	for _, m := range msgs {
		estimatedTokens += len(m.Content) / 4
	}

	limiter := e.getLimiter(slot)
	if err := limiter.Acquire(ctx, estimatedTokens); err != nil {
		return nil, fmt.Errorf("rate limiter acquire error: %w", err)
	}

	var actualTokens int
	defer func() {
		limiter.Release(estimatedTokens, actualTokens)
	}()

	// Circuit breaker gate — isolated per provider host so one upstream failure doesn't block peers
	breaker := e.breakerRegistry.GetOrCreate(slotBreakerKey(slot))
	if !breaker.Allow() {
		return nil, fmt.Errorf("%w for provider '%s'", ErrCircuitOpen, string(slot.Provider))
	}

	res, err := executeAndInstrumentLLM(ctx, mod, slot, req, "engine-slot", "")
	if err != nil {
		classified := ClassifyLLMError(err, 0, string(slot.Provider))
		if classified.Category == CategoryTransient {
			breaker.RecordFailure()
		}

		// Only arm limiter cooldown on rate-limit errors, scoped to this exact credential key
		if classified.Category == CategoryRateLimit {
			cooldown := 30 * time.Second
			if slot.CooldownMs > 0 {
				cooldown = time.Duration(slot.CooldownMs) * time.Millisecond
			}
			limiter.ArmCooldown(cooldown)
		}
		return nil, err
	}

	breaker.RecordSuccess()
	actualTokens = res.Usage.TotalTokens
	return res, nil
}
