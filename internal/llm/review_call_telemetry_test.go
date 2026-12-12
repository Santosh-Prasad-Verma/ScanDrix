package llm

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/scandrix/backend/internal/core/observability"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
)

type captureSpanProcessor struct {
	mu    sync.Mutex
	spans []*observability.SpanData
}

func (c *captureSpanProcessor) OnStart(context.Context, observability.Span) {}
func (c *captureSpanProcessor) OnEnd(s *observability.SpanData) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spans = append(c.spans, s)
}
func (c *captureSpanProcessor) ForceFlush(context.Context) error { return nil }
func (c *captureSpanProcessor) Shutdown(context.Context) error   { return nil }

type stubProviderModule struct {
	execFn func(context.Context, byok.NormalizedModel, kernel.ExecutionRequest) (*kernel.ExecutionResult, error)
}

func (s *stubProviderModule) ID() string        { return "stub" }
func (s *stubProviderModule) Aliases() []string { return nil }
func (s *stubProviderModule) Label() string     { return "Stub" }
func (s *stubProviderModule) Doc() string       { return "" }
func (s *stubProviderModule) Capabilities(string) kernel.ModelCapabilities {
	return kernel.ModelCapabilities{}
}
func (s *stubProviderModule) ReasoningTraits(byok.NormalizedModel) kernel.ModelReasoningTraits {
	return kernel.ModelReasoningTraits{}
}
func (s *stubProviderModule) TemperaturePolicy(byok.NormalizedModel) *kernel.TemperaturePolicy {
	return nil
}
func (s *stubProviderModule) SystemCacheControl(byok.NormalizedModel) map[string]any { return nil }
func (s *stubProviderModule) UIFields() []kernel.FieldDescriptor                     { return nil }
func (s *stubProviderModule) ModelListing(string) *kernel.ModelListing               { return nil }
func (s *stubProviderModule) Execute(ctx context.Context, cfg byok.NormalizedModel, req kernel.ExecutionRequest) (*kernel.ExecutionResult, error) {
	return s.execFn(ctx, cfg, req)
}

func TestExecuteAndInstrumentLLM_EmitsGenAISpanAttributes(t *testing.T) {
	prev := observability.GetGlobalTracer()
	defer observability.SetGlobalTracer(prev)

	capProc := &captureSpanProcessor{}
	observability.SetGlobalTracer(observability.NewTracer("llm-test", func(tc *observability.TracerConfig) {
		tc.Processors = []observability.SpanProcessor{capProc}
	}))

	slot := byok.NormalizedModel{Provider: byok.ProviderAnthropic, Model: "claude-3-7-sonnet"}

	// Success case
	okMod := &stubProviderModule{
		execFn: func(_ context.Context, _ byok.NormalizedModel, _ kernel.ExecutionRequest) (*kernel.ExecutionResult, error) {
			return &kernel.ExecutionResult{
				Text:         "ok",
				FinishReason: "stop",
				Usage: kernel.TokenUsage{
					InputTokens:  120,
					OutputTokens: 45,
					TotalTokens:  165,
				},
			}, nil
		},
	}
	res, err := executeAndInstrumentLLM(context.Background(), okMod, slot, kernel.ExecutionRequest{}, "code-review", "org-123")
	if err != nil || res == nil || res.Text != "ok" {
		t.Fatalf("unexpected result: res=%v err=%v", res, err)
	}

	// Error case
	errMod := &stubProviderModule{
		execFn: func(_ context.Context, _ byok.NormalizedModel, _ kernel.ExecutionRequest) (*kernel.ExecutionResult, error) {
			return nil, errors.New("upstream 429")
		},
	}
	_, err = executeAndInstrumentLLM(context.Background(), errMod, slot, kernel.ExecutionRequest{}, "code-review", "org-123")
	if err == nil {
		t.Fatal("expected error from errMod")
	}

	capProc.mu.Lock()
	defer capProc.mu.Unlock()
	if len(capProc.spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(capProc.spans))
	}

	okSpan := capProc.spans[0]
	if okSpan.Status.Code != observability.StatusOK || okSpan.Kind != observability.SpanKindClient {
		t.Fatalf("unexpected ok span status/kind: %+v %v", okSpan.Status, okSpan.Kind)
	}
	if okSpan.Attributes[observability.GenAISystem] != "anthropic" ||
		okSpan.Attributes[observability.GenAIProviderName] != "anthropic" ||
		okSpan.Attributes[observability.GenAIRequestModel] != "claude-3-7-sonnet" ||
		okSpan.Attributes[observability.GenAIUsageInputTokens] != 120 ||
		okSpan.Attributes[observability.GenAIUsageOutputTokens] != 45 ||
		okSpan.Attributes[observability.GenAIRunName] != "code-review" ||
		okSpan.Attributes[observability.GenAIAgentName] != "code-review" {
		t.Fatalf("missing GenAI attributes on span: %#v", okSpan.Attributes)
	}
	reasons, _ := okSpan.Attributes[observability.GenAIResponseFinishReasons].([]string)
	if len(reasons) != 1 || reasons[0] != "stop" {
		t.Fatalf("expected finish_reasons=[\"stop\"], got %#v", okSpan.Attributes[observability.GenAIResponseFinishReasons])
	}
	costUSD, _ := okSpan.Attributes[observability.GenAIUsageCostUSD].(float64)
	if costUSD <= 0 {
		t.Fatalf("expected positive computed gen_ai.usage.cost_usd, got %#v", okSpan.Attributes[observability.GenAIUsageCostUSD])
	}

	errSpan := capProc.spans[1]
	if errSpan.Status.Code != observability.StatusError {
		t.Fatalf("expected error status on second span, got %+v", errSpan.Status)
	}
	if errSpan.Attributes[observability.ErrorType] == "" {
		t.Fatalf("expected error.type attribute on error span, got %#v", errSpan.Attributes)
	}
}
