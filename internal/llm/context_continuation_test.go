package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/agentloop"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
)

func TestBuildManagedCandidateChain_StrictMistralGeminiGroqMultiKeyOrder(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "m-k1")
	t.Setenv("MISTRAL_API_KEYS", "m-k1,m-k2,m-k3")
	t.Setenv("GEMINI_API_KEY", "g-k1")
	t.Setenv("GEMINI_API_KEYS", "g-k1,g-k2,g-k3")
	t.Setenv("GROQ_API_KEY", "q-k1")
	t.Setenv("GROQ_API_KEYS", "q-k1,q-k2")
	t.Setenv("OPENROUTER_API_KEY", "or-k1")
	t.Setenv("AI_MODEL_DEFAULT", "nvidia/nemotron-3-ultra-550b-a55b:free")
	t.Setenv("COHERE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")

	gw := NewGateway("", "", "", "")
	candidates, err := gw.ResolveReviewSlotCandidates(ReviewRequest{
		WorkspaceID: uuid.New(),
	})
	if err != nil {
		t.Fatalf("ResolveReviewSlotCandidates failed: %v", err)
	}

	var firstMistral, firstGemini, firstGroq, firstOpenRouter = -1, -1, -1, -1
	mistralLargeKeys := make(map[string]bool)
	geminiFlashKeys := make(map[string]bool)
	groqKeys := make(map[string]bool)

	for idx, c := range candidates {
		switch {
		case strings.Contains(c.BaseURL, "mistral.ai"):
			if firstMistral == -1 {
				firstMistral = idx
			}
			if c.Model == byok.DefaultMistralTrialModel {
				mistralLargeKeys[c.APIKey] = true
			}
		case c.Provider == byok.ProviderGoogleGemini:
			if firstGemini == -1 {
				firstGemini = idx
			}
			if c.Model == byok.DefaultGeminiTrialModel {
				geminiFlashKeys[c.APIKey] = true
			}
		case strings.Contains(c.BaseURL, "groq.com"):
			if firstGroq == -1 {
				firstGroq = idx
			}
			groqKeys[c.APIKey] = true
		case c.Provider == byok.ProviderOpenRouter:
			if firstOpenRouter == -1 {
				firstOpenRouter = idx
			}
		}
	}

	if !(firstMistral >= 0 && firstMistral < firstGemini && firstGemini < firstGroq && firstGroq < firstOpenRouter) {
		t.Fatalf("expected strict Mistral (%d) -> Gemini (%d) -> Groq (%d) -> OpenRouter (%d) order",
			firstMistral, firstGemini, firstGroq, firstOpenRouter)
	}
	if len(mistralLargeKeys) != 3 {
		t.Fatalf("expected all 3 mistral keys in candidate chain, got %d", len(mistralLargeKeys))
	}
	if len(geminiFlashKeys) != 3 {
		t.Fatalf("expected all 3 gemini keys in candidate chain, got %d", len(geminiFlashKeys))
	}
	if len(groqKeys) != 2 {
		t.Fatalf("expected both groq keys in candidate chain, got %d", len(groqKeys))
	}
}

func TestBuildChatCandidateChain_StrictCloudflareOpenRouterRequestyCohereOrder(t *testing.T) {
	t.Setenv("CLOUDFLARE_AI_API_TOKENS", "cf-tok-1,cf-tok-2")
	t.Setenv("CLOUDFLARE_AI_ACCOUNT_ID", "acc-xyz")
	t.Setenv("CLOUDFLARE_AI_MODEL", "@cf/meta/llama-3.3-70b-instruct-fp8-fast")
	t.Setenv("OPENROUTER_API_KEY", "or-chat-key")
	t.Setenv("OPENROUTER_CHAT_MODEL", "nvidia/nemotron-3-ultra-550b-a55b:free")
	t.Setenv("REQUESTY_API_KEY", "rq-key")
	t.Setenv("REQUESTY_BASE_URL", "https://router.requesty.ai/v1")
	t.Setenv("REQUESTY_MODEL", "nvidia/nemotron-3-ultra-550b-a55b")
	t.Setenv("COHERE_API_KEY", "cohere-chat-key")
	t.Setenv("COHERE_CHAT_MODEL", "command-a-03-2025")

	gw := NewGateway("", "", "", "")
	candidates, err := gw.ResolveChatSlotCandidates("")
	if err != nil {
		t.Fatalf("ResolveChatSlotCandidates failed: %v", err)
	}
	if len(candidates) < 6 {
		t.Fatalf("expected at least 6 chat candidates, got %d", len(candidates))
	}
	if !strings.Contains(candidates[0].BaseURL, "api.cloudflare.com") || candidates[0].APIKey != "cf-tok-1" {
		t.Fatalf("expected Cloudflare AI token 1 first, got %+v", candidates[0])
	}
	if !strings.Contains(candidates[1].BaseURL, "api.cloudflare.com") || candidates[1].APIKey != "cf-tok-2" {
		t.Fatalf("expected Cloudflare AI token 2 second, got %+v", candidates[1])
	}
	// Secondary Cloudflare model fallback slots follow primary CF model across all tokens before OpenRouter
	openRouterIdx := -1
	requestyIdx := -1
	cohereIdx := -1
	for idx, c := range candidates {
		if c.Provider == byok.ProviderOpenRouter && c.Model == "nvidia/nemotron-3-ultra-550b-a55b:free" && openRouterIdx == -1 {
			openRouterIdx = idx
		}
		if strings.Contains(c.BaseURL, "router.requesty.ai") && c.Model == "nvidia/nemotron-3-ultra-550b-a55b" && requestyIdx == -1 {
			requestyIdx = idx
		}
		if strings.Contains(c.BaseURL, "cohere.ai") && c.Model == "command-a-03-2025" && cohereIdx == -1 {
			cohereIdx = idx
		}
	}
	if !(openRouterIdx >= 2 && openRouterIdx < requestyIdx && requestyIdx < cohereIdx) {
		t.Fatalf("expected Cloudflare -> OpenRouter (%d) -> Requesty (%d) -> Cohere (%d)", openRouterIdx, requestyIdx, cohereIdx)
	}
}

func TestExecuteWithCandidateFallback_CredentialCooldownSkipsExhaustedKeys(t *testing.T) {
	defaultCredentialHealth.Reset()
	defer defaultCredentialHealth.Reset()

	var key1Hits, key2Hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer key-1" {
			atomic.AddInt32(&key1Hits, 1)
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"insufficient_quota"}}`))
			return
		}
		atomic.AddInt32(&key2Hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":5}}`))
	}))
	defer srv.Close()

	candidates := []*byok.NormalizedModel{
		{Provider: byok.ProviderOpenAICompatible, Model: "mistral-large-latest", APIKey: "key-1", BaseURL: srv.URL},
		{Provider: byok.ProviderOpenAICompatible, Model: "mistral-small-latest", APIKey: "key-1", BaseURL: srv.URL},
		{Provider: byok.ProviderOpenAICompatible, Model: "mistral-large-latest", APIKey: "key-2", BaseURL: srv.URL},
	}

	callFn := func(ctx context.Context, slot *byok.NormalizedModel) (*ReviewCallResult, error) {
		return RunTextReviewCall(ctx, TextReviewCallParams{
			BaseReviewCallParams: BaseReviewCallParams{
				Slot:    slot,
				System:  "sys",
				User:    "usr",
				RunName: "cooldown-test",
			},
		})
	}

	// First request: key-1 fails once on mistral-large-latest, skips mistral-small-latest on same exhausted key-1, succeeds on key-2
	_, used1, err := executeWithCandidateFallback(context.Background(), candidates, nil, "turn-1", callFn)
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if used1 == nil || used1.APIKey != "key-2" {
		t.Fatalf("expected key-2 to succeed on turn 1, got %+v", used1)
	}
	if atomic.LoadInt32(&key1Hits) != 1 {
		t.Fatalf("expected key-1 to be called only once in session (skipping secondary model on same key), got %d", key1Hits)
	}

	// Second request: key-1 is in cooldown, so key-2 executes directly without hitting key-1 again
	_, used2, err := executeWithCandidateFallback(context.Background(), candidates, nil, "turn-2", callFn)
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if used2 == nil || used2.APIKey != "key-2" {
		t.Fatalf("expected key-2 on turn 2, got %+v", used2)
	}
	if atomic.LoadInt32(&key1Hits) != 1 || atomic.LoadInt32(&key2Hits) != 2 {
		t.Fatalf("expected cooled-down key-1 skipped on turn 2 (hits: k1=%d, k2=%d)", key1Hits, key2Hits)
	}
}

func TestRunLoopWithCandidates_ResumesAtFailedStepPreservingToolHistory(t *testing.T) {
	defaultCredentialHealth.Reset()
	defer defaultCredentialHealth.Reset()

	var mu sync.Mutex
	var k2Payload string
	var k1Calls, k2Calls, toolExecCount int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		auth := r.Header.Get("Authorization")
		if auth == "Bearer loop-k1" {
			n := atomic.AddInt32(&k1Calls, 1)
			if n == 1 {
				// Step 1 on k1 asks to invoke inspect_symbol
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"tc_1","type":"function","function":{"name":"inspect_symbol","arguments":"{\"name\":\"Auth\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":12}}`))
				return
			}
			// Step 2 on k1 hits credit limit
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"credits exhausted"}}`))
			return
		}

		// Step 2 failover on k2 must receive Step 1 tool call AND tool result intact
		atomic.AddInt32(&k2Calls, 1)
		mu.Lock()
		k2Payload = string(raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Verified Auth vulnerability from step-1 tool output"},"finish_reason":"stop"}],"usage":{"total_tokens":20}}`))
	}))
	defer srv.Close()

	candidates := []*byok.NormalizedModel{
		{Provider: byok.ProviderOpenAICompatible, Model: "mistral-large-latest", APIKey: "loop-k1", BaseURL: srv.URL},
		{Provider: byok.ProviderOpenAICompatible, Model: "gemini-2.5-flash", APIKey: "loop-k2", BaseURL: srv.URL},
	}

	eng := NewEngine()
	tools := []kernel.ToolDefinition{{
		Name:        "inspect_symbol",
		Description: "Inspect code symbol",
		Parameters:  map[string]any{"type": "object"},
	}}
	initialMessages := []map[string]any{
		{"role": "system", "content": "Review code carefully."},
		{"role": "user", "content": "Inspect PR diff."},
	}

	res, usedSlot, err := eng.RunLoopWithCandidates(
		context.Background(),
		candidates,
		initialMessages,
		tools,
		func(ctx context.Context, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			atomic.AddInt32(&toolExecCount, 1)
			return agentloop.ToolResult{
				ToolCallID: call.ID,
				Content:    "STEP1_FINDING_UNIQUE_TOKEN_SQLI",
			}, nil
		},
		4,
		nil,
	)
	if err != nil {
		t.Fatalf("RunLoopWithCandidates failed: %v", err)
	}
	if atomic.LoadInt32(&toolExecCount) != 1 {
		t.Fatalf("expected Step 1 tool to run exactly once without restarting from step 1, got %d", toolExecCount)
	}
	if atomic.LoadInt32(&k1Calls) != 2 || atomic.LoadInt32(&k2Calls) != 1 {
		t.Fatalf("expected k1=2 (step1 ok, step2 402) -> k2=1 (resume step2), got k1=%d k2=%d", k1Calls, k2Calls)
	}
	if usedSlot == nil || usedSlot.APIKey != "loop-k2" {
		t.Fatalf("expected failover slot loop-k2, got %+v", usedSlot)
	}
	mu.Lock()
	payload := k2Payload
	mu.Unlock()
	if !strings.Contains(payload, "STEP1_FINDING_UNIQUE_TOKEN_SQLI") || !strings.Contains(payload, "inspect_symbol") {
		t.Fatalf("expected k2 step-2 request to contain Step 1 tool call and tool result context, got: %s", payload)
	}
	if !strings.Contains(res.FinalAnswer, "Verified Auth vulnerability") {
		t.Fatalf("unexpected final answer %q", res.FinalAnswer)
	}
}

func TestGenerateChatResponse_PreservesHistoryAndContinuesOnLengthCutoff(t *testing.T) {
	defaultCredentialHealth.Reset()
	defer defaultCredentialHealth.Reset()

	var requests []map[string]any
	var mu sync.Mutex
	var step int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		requests = append(requests, decoded)
		mu.Unlock()

		n := atomic.AddInt32(&step, 1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ScanDrix supports"},"finish_reason":"length"}],"usage":{"total_tokens":10}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":" GitHub and GitLab PRs."},"finish_reason":"stop"}],"usage":{"total_tokens":10}}`))
	}))
	defer srv.Close()

	gw := NewGateway("", "", "", srv.URL)
	reply, err := gw.GenerateChatResponseWithModel(
		context.Background(),
		"",
		"You are ScanDrix assistant.",
		[]ChatMessage{
			{Role: "user", Content: "Earlier question 1"},
			{Role: "assistant", Content: "Earlier answer 1"},
		},
		"Which SCM providers are supported?",
	)
	if err != nil {
		t.Fatalf("GenerateChatResponseWithModel failed: %v", err)
	}
	if reply != "ScanDrix supports GitHub and GitLab PRs." {
		t.Fatalf("expected stitched continuation reply, got %q", reply)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests for length continuation, got %d", len(requests))
	}
	secondBytes, _ := json.Marshal(requests[1])
	secondStr := string(secondBytes)
	if !strings.Contains(secondStr, "Earlier question 1") || !strings.Contains(secondStr, "ScanDrix supports") {
		t.Fatalf("expected continuation request to retain history + partial output, got: %s", secondStr)
	}
}

func TestExecuteWithCandidateFallback_GeminiPerModel429DoesNotBlockSameKeyModels(t *testing.T) {
	defaultCredentialHealth.Reset()
	defer defaultCredentialHealth.Reset()

	candidates := []*byok.NormalizedModel{
		{Provider: byok.ProviderGoogleGemini, Model: "gemini-3.8-flash", APIKey: "same-gemini-key"},
		{Provider: byok.ProviderGoogleGemini, Model: "gemini-4-hydrogen", APIKey: "same-gemini-key"},
	}

	var calls int32
	res, used, err := executeWithCandidateFallback(context.Background(), candidates, nil, "gemini-per-model-429", func(ctx context.Context, slot *byok.NormalizedModel) (string, error) {
		atomic.AddInt32(&calls, 1)
		if slot.Model == "gemini-3.8-flash" {
			return "", errors.New("gemini api error (status 429): You exceeded your current quota for model gemini-3.8-flash")
		}
		return "ok-from-hydrogen", nil
	})
	if err != nil {
		t.Fatalf("expected fallback to gemini-4-hydrogen on same Gemini key, got %v", err)
	}
	if atomic.LoadInt32(&calls) != 2 || res != "ok-from-hydrogen" || used == nil || used.Model != "gemini-4-hydrogen" {
		t.Fatalf("unexpected result: calls=%d res=%q used=%+v", calls, res, used)
	}
}

func TestExecuteWithCandidateFallback_CascadesOnPerAttemptTimeout(t *testing.T) {
	defaultCredentialHealth.Reset()
	defer defaultCredentialHealth.Reset()

	candidates := []*byok.NormalizedModel{
		{Provider: byok.ProviderGoogleGemini, Model: "gemini-3.6-flash", APIKey: "g-k1"},
		{Provider: byok.ProviderOpenAICompatible, Model: "openai/gpt-oss-120b", APIKey: "q-k1", BaseURL: "https://api.groq.com/openai/v1"},
	}

	res, used, err := executeWithCandidateFallback(context.Background(), candidates, nil, "timeout-cascade", func(ctx context.Context, slot *byok.NormalizedModel) (string, error) {
		if slot.Provider == byok.ProviderGoogleGemini {
			return "", errors.New("gemini request error: context deadline exceeded (Client.Timeout exceeded while awaiting headers)")
		}
		return "ok-from-groq", nil
	})
	if err != nil {
		t.Fatalf("expected cascade after single-attempt timeout, got %v", err)
	}
	if res != "ok-from-groq" || used == nil || used.Model != "openai/gpt-oss-120b" {
		t.Fatalf("unexpected timeout cascade result: res=%q used=%+v", res, used)
	}
}
