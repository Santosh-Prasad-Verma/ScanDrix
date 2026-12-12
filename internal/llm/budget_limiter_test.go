package llm_test

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/llm"
)

type budgetEvalHook struct {
	calls     atomic.Int32
	malformed bool
}

func (h *budgetEvalHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (h *budgetEvalHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		name := strings.ToLower(cmd.Name())
		if name == "eval" || name == "evalsha" {
			h.calls.Add(1)
			if rawCmd, ok := cmd.(*redis.Cmd); ok && h.malformed {
				// Return malformed 2-element slice instead of 4 elements.
				rawCmd.SetVal([]any{int64(1), int64(0)})
				return nil
			}
		}
		return next(ctx, cmd)
	}
}

func (h *budgetEvalHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestTokenBudgetLimiterBYOKAndPlatformQuota(t *testing.T) {
	limiter := llm.NewTokenBudgetLimiter()
	wsID := uuid.New()

	// 1. Configure workspace budget: 100k monthly limit, 10k burst limit/min, BYOK disabled
	limiter.SetBudget(llm.WorkspaceTokenBudget{
		WorkspaceID:       wsID,
		BYOKEnabled:       false,
		MonthlyTokenLimit: 100_000,
		BurstLimitPerMin:  10_000,
		LastMinuteWindow:  time.Now().UTC(),
		LastMonthWindow:   time.Now().UTC(),
	})

	// 2. Consume 5k tokens (within burst and monthly limits)
	if err := limiter.ConsumeTokens(wsID, 5000); err != nil {
		t.Fatalf("expected tokens to be consumed successfully, got error: %v", err)
	}

	snap, exists := limiter.GetQuotaSnapshot(wsID)
	if !exists || snap.UsedThisMonth != 5000 || snap.RemainingMonth != 95000 {
		t.Fatalf("unexpected quota snapshot: %+v", snap)
	}

	// 3. Exceed burst limit (request 6k tokens -> 5k + 6k = 11k > 10k burst cap)
	if err := limiter.ConsumeTokens(wsID, 6000); err == nil {
		t.Fatalf("expected burst limit error, got nil")
	}

	// 4. Test BYOK mode: Enable BYOK
	limiter.SetBYOK(wsID, true)
	snapBYOK, _ := limiter.GetQuotaSnapshot(wsID)
	if !snapBYOK.BYOKEnabled {
		t.Fatalf("expected BYOK to be enabled")
	}

	// 5. Consume tokens under BYOK (should bypass monthly limit check)
	limiter.SyncUsageFromDB(wsID, 120_000) // Already above 100k platform limit
	if err := limiter.ConsumeTokensWithBYOK(wsID, 1000, true); err != nil {
		t.Fatalf("expected BYOK token consumption to bypass platform monthly limit, got err: %v", err)
	}
}

func TestAssertPromptFitsContext(t *testing.T) {
	// 1. Small prompt fits in 8k context window (e.g. 100 chars ~ 25 tokens + 2048 reserve = 2073 < 8192)
	smallPrompt := "Analyze this small 10 line git diff"
	if err := llm.AssertPromptFitsContext(smallPrompt, 8192); err != nil {
		t.Fatalf("expected small prompt to fit context window, got %v", err)
	}

	// 2. Large prompt exceeds 4k context window (e.g. 16,000 chars ~ 4000 tokens + 2048 reserve = 6048 > 4096)
	largePrompt := string(make([]byte, 16_000))
	if err := llm.AssertPromptFitsContext(largePrompt, 4096); err == nil {
		t.Fatal("expected large prompt to exceed 4096 context window")
	}

	// 3. Zero or negative contextWindow skips check
	if err := llm.AssertPromptFitsContext(largePrompt, 0); err != nil {
		t.Fatalf("expected 0 context window to skip check, got %v", err)
	}
}

func TestTokenBudgetLimiter_FailClosedWhenRedisUnreachable(t *testing.T) {
	limiter := llm.NewTokenBudgetLimiter()
	rdb := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 50 * time.Millisecond,
		ReadTimeout: 50 * time.Millisecond,
		MaxRetries:  0,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	limiter.SetRedisClient(rdb, true)

	wsID := uuid.New()
	limiter.SetBudget(llm.WorkspaceTokenBudget{
		WorkspaceID:       wsID,
		BYOKEnabled:       false,
		MonthlyTokenLimit: 100_000,
		BurstLimitPerMin:  10_000,
		LastMinuteWindow:  time.Now().UTC(),
		LastMonthWindow:   time.Now().UTC(),
	})

	// Non-BYOK must fail closed when distributed Redis quota backend is unreachable.
	if err := limiter.ConsumeTokens(wsID, 100); err == nil {
		t.Fatal("expected fail-closed error when Redis quota backend is unreachable")
	}

	// BYOK calls bypass distributed platform token quota checks cleanly.
	if err := limiter.ConsumeTokensWithBYOK(wsID, 100, true); err != nil {
		t.Fatalf("expected BYOK call to bypass unreachable Redis quota error, got %v", err)
	}
}

func TestTokenBudgetLimiter_FailClosedNilClientMalformedAndCircuitBreaker(t *testing.T) {
	t.Run("nil redis client fails closed for platform quota when SetFailClosed(true)", func(t *testing.T) {
		limiter := llm.NewTokenBudgetLimiter()
		limiter.SetFailClosed(true)
		wsID := uuid.New()
		limiter.SetBudget(llm.WorkspaceTokenBudget{
			WorkspaceID:       wsID,
			MonthlyTokenLimit: 100_000,
			BurstLimitPerMin:  10_000,
		})

		if err := limiter.ConsumeTokens(wsID, 100); err == nil {
			t.Fatal("expected fail-closed error when Redis client is nil")
		}
		if err := limiter.ConsumeTokensWithBYOK(wsID, 100, true); err != nil {
			t.Fatalf("expected BYOK invocation to bypass nil Redis fail-closed error, got %v", err)
		}
	})

	t.Run("malformed Lua script response fails closed", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer rdb.Close()
		hook := &budgetEvalHook{malformed: true}
		rdb.AddHook(hook)

		limiter := llm.NewTokenBudgetLimiter()
		limiter.SetRedisClient(rdb, true)
		wsID := uuid.New()
		limiter.SetBudget(llm.WorkspaceTokenBudget{
			WorkspaceID:       wsID,
			MonthlyTokenLimit: 100_000,
			BurstLimitPerMin:  10_000,
		})

		if err := limiter.ConsumeTokens(wsID, 100); err == nil {
			t.Fatal("expected fail-closed error on malformed token quota Lua script response")
		}
	})

	t.Run("circuit breaker opens after repeated Redis errors and stops hammering Redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: 0})
		defer rdb.Close()
		hook := &budgetEvalHook{}
		rdb.AddHook(hook)
		mr.Close()

		limiter := llm.NewTokenBudgetLimiter()
		limiter.SetRedisClient(rdb, true)
		wsID := uuid.New()
		limiter.SetBudget(llm.WorkspaceTokenBudget{
			WorkspaceID:       wsID,
			MonthlyTokenLimit: 100_000,
			BurstLimitPerMin:  10_000,
		})

		for i := 0; i < 5; i++ {
			if err := limiter.ConsumeTokens(wsID, 50); err == nil {
				t.Fatalf("call %d: expected Redis failure", i+1)
			}
		}
		callsAfterTrip := hook.calls.Load()

		// Next call must trip fast via open circuit without hitting Redis again.
		if err := limiter.ConsumeTokens(wsID, 50); err == nil {
			t.Fatal("expected open circuit error")
		}
		if got := hook.calls.Load(); got != callsAfterTrip {
			t.Fatalf("expected open circuit to skip Redis calls (before=%d, after=%d)", callsAfterTrip, got)
		}
	})
}
