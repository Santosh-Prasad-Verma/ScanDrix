package llm

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// WorkspaceTokenBudget defines token quotas and BYOK configuration per organization.
type WorkspaceTokenBudget struct {
	WorkspaceID       uuid.UUID `json:"workspace_id"`
	BYOKEnabled       bool      `json:"byok_enabled"`
	MonthlyTokenLimit int64     `json:"monthly_token_limit"` // e.g. 10,000,000 tokens
	BurstLimitPerMin  int64     `json:"burst_limit_per_min"` // e.g. 500,000 tokens/min
	UsedThisMonth     int64     `json:"used_this_month"`
	UsedThisMinute    int64     `json:"used_this_minute"`
	LastMinuteWindow  time.Time `json:"last_minute_window"`
	LastMonthWindow   time.Time `json:"last_month_window"`
}

// QuotaSnapshot details real-time token headroom and billing period progress.
type QuotaSnapshot struct {
	WorkspaceID       uuid.UUID `json:"workspace_id"`
	BYOKEnabled       bool      `json:"byok_enabled"`
	MonthlyTokenLimit int64     `json:"monthly_token_limit"`
	UsedThisMonth     int64     `json:"used_this_month"`
	RemainingMonth    int64     `json:"remaining_month"`
	PercentUsed       float64   `json:"percent_used"`
	BurstLimitPerMin  int64     `json:"burst_limit_per_min"`
	UsedThisMinute    int64     `json:"used_this_minute"`
	IsExhausted       bool      `json:"is_exhausted"`
}

// TokenBudgetLimiter enforces consumption quotas and BYOK isolation across multi-tenant review workflows.
type TokenBudgetLimiter struct {
	mu               sync.Mutex
	budgets          map[uuid.UUID]*WorkspaceTokenBudget
	rdb              *redis.Client
	failClosed       bool
	failureCount     int
	circuitOpenUntil time.Time
}

const (
	budgetFailureThreshold = 5
	budgetCircuitCooldown  = 30 * time.Second
)

func NewTokenBudgetLimiter() *TokenBudgetLimiter {
	return &TokenBudgetLimiter{
		budgets: make(map[uuid.UUID]*WorkspaceTokenBudget),
	}
}

// SetFailClosed toggles fail-closed enforcement for non-BYOK platform quota checks.
func (l *TokenBudgetLimiter) SetFailClosed(failClosed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failClosed = failClosed
}

// SetRedisClient attaches a shared Redis client so token quotas synchronize across pods.
// When failClosed is true, Redis errors reject quota consumption rather than silently allowing unbounded spend.
func (l *TokenBudgetLimiter) SetRedisClient(rdb *redis.Client, failClosed ...bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rdb = rdb
	l.failureCount = 0
	l.circuitOpenUntil = time.Time{}
	if len(failClosed) > 0 {
		l.failClosed = failClosed[0]
	}
}

var consumeTokenQuotaScript = redis.NewScript(`
local monthKey = KEYS[1]
local minKey = KEYS[2]
local req = tonumber(ARGV[1])
local monthlyLimit = tonumber(ARGV[2])
local burstLimit = tonumber(ARGV[3])
local monthTTL = tonumber(ARGV[4])
local minTTL = tonumber(ARGV[5])
local skipMonthly = tonumber(ARGV[6])

local curMin = tonumber(redis.call("GET", minKey) or "0")
if burstLimit > 0 and (curMin + req) > burstLimit then
    return {0, 2, tonumber(redis.call("GET", monthKey) or "0"), curMin}
end

local curMonth = tonumber(redis.call("GET", monthKey) or "0")
if skipMonthly == 0 and monthlyLimit > 0 and (curMonth + req) > monthlyLimit then
    return {0, 1, curMonth, curMin}
end

local newMin = redis.call("INCRBY", minKey, req)
redis.call("EXPIRE", minKey, minTTL)

local newMonth = curMonth
if skipMonthly == 0 then
    newMonth = redis.call("INCRBY", monthKey, req)
    redis.call("EXPIRE", monthKey, monthTTL)
end

return {1, 0, newMonth, newMin}
`)

func (l *TokenBudgetLimiter) syncConfigToRedis(b *WorkspaceTokenBudget) {
	if l.rdb == nil || b == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cfgKey := fmt.Sprintf("quota:token:cfg:%s", b.WorkspaceID.String())
	byokStr := "0"
	if b.BYOKEnabled {
		byokStr = "1"
	}
	_ = l.rdb.HSet(ctx, cfgKey, map[string]any{
		"monthly_limit": b.MonthlyTokenLimit,
		"burst_limit":   b.BurstLimitPerMin,
		"byok":          byokStr,
	}).Err()
	_ = l.rdb.Expire(ctx, cfgKey, 45*24*time.Hour).Err()
}

// SetBudget registers or updates token quotas for a workspace.
func (l *TokenBudgetLimiter) SetBudget(b WorkspaceTokenBudget) {
	l.mu.Lock()
	now := time.Now().UTC()
	if b.LastMinuteWindow.IsZero() {
		b.LastMinuteWindow = now
	}
	if b.LastMonthWindow.IsZero() {
		b.LastMonthWindow = now
	}
	cp := b
	l.budgets[b.WorkspaceID] = &cp
	l.syncConfigToRedis(&cp)
	l.mu.Unlock()
}

// SetBYOK updates the Bring-Your-Own-Key state for a workspace.
func (l *TokenBudgetLimiter) SetBYOK(workspaceID uuid.UUID, enabled bool) {
	l.mu.Lock()
	b, ok := l.budgets[workspaceID]
	if ok {
		b.BYOKEnabled = enabled
	} else {
		now := time.Now().UTC()
		b = &WorkspaceTokenBudget{
			WorkspaceID:      workspaceID,
			BYOKEnabled:      enabled,
			LastMinuteWindow: now,
			LastMonthWindow:  now,
		}
		l.budgets[workspaceID] = b
	}
	l.syncConfigToRedis(b)
	l.mu.Unlock()
}

// SyncUsageFromDB synchronizes active counters with PostgreSQL token usage records.
func (l *TokenBudgetLimiter) SyncUsageFromDB(workspaceID uuid.UUID, usedThisMonth int64) {
	l.mu.Lock()
	b, ok := l.budgets[workspaceID]
	if ok {
		b.UsedThisMonth = usedThisMonth
	}
	rdb := l.rdb
	l.mu.Unlock()

	if rdb != nil && usedThisMonth > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		monthKey := fmt.Sprintf("quota:token:month:%s:%s", workspaceID.String(), time.Now().UTC().Format("2006-01"))
		cur, err := rdb.Get(ctx, monthKey).Int64()
		if err != nil || usedThisMonth > cur {
			_ = rdb.Set(ctx, monthKey, usedThisMonth, 45*24*time.Hour).Err()
		}
	}
}

// ConsumeTokens verifies and reserves tokens for an LLM review invocation.
func (l *TokenBudgetLimiter) ConsumeTokens(workspaceID uuid.UUID, requestedTokens int64) error {
	return l.ConsumeTokensWithBYOK(workspaceID, requestedTokens, false)
}

// ConsumeTokensWithBYOK verifies quota against platform limits vs BYOK custom credentials.
func (l *TokenBudgetLimiter) ConsumeTokensWithBYOK(workspaceID uuid.UUID, requestedTokens int64, isBYOKInvocation bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now().UTC()
	budget, exists := l.budgets[workspaceID]
	if !exists {
		// Apply baseline Community tier quota (500,000 monthly tokens, 50,000 burst tokens/min)
		budget = &WorkspaceTokenBudget{
			WorkspaceID:       workspaceID,
			MonthlyTokenLimit: 500000,
			BurstLimitPerMin:  50000,
			LastMinuteWindow:  now,
			LastMonthWindow:   now,
		}
		l.budgets[workspaceID] = budget
	}

	// Pull latest cross-pod quota configuration from Redis if present.
	if l.rdb == nil {
		if l.failClosed && !isBYOKInvocation {
			return fmt.Errorf("token budget store unavailable (fail-closed): redis client not configured")
		}
	} else {
		if !l.circuitOpenUntil.IsZero() && now.Before(l.circuitOpenUntil) {
			if l.failClosed && !isBYOKInvocation {
				return fmt.Errorf("token budget store circuit open (fail-closed): retry after %s", l.circuitOpenUntil.Sub(now).Round(time.Second))
			}
			slog.Warn("TokenBudgetLimiter circuit open; falling back to local bucket", "workspace_id", workspaceID)
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			cfgKey := fmt.Sprintf("quota:token:cfg:%s", workspaceID.String())
			vals, cfgErr := l.rdb.HGetAll(ctx, cfgKey).Result()
			if cfgErr != nil {
				cancel()
				l.failureCount++
				if l.failureCount >= budgetFailureThreshold {
					l.circuitOpenUntil = now.Add(budgetCircuitCooldown)
				}
				if l.failClosed && !isBYOKInvocation {
					return fmt.Errorf("token budget config store unavailable (fail-closed): %w", cfgErr)
				}
				slog.Warn("TokenBudgetLimiter Redis config lookup failed; falling back to local bucket", "workspace_id", workspaceID, "error", cfgErr)
			} else {
				if len(vals) > 0 {
					if ml, err := strconv.ParseInt(vals["monthly_limit"], 10, 64); err == nil {
						budget.MonthlyTokenLimit = ml
					}
					if bl, err := strconv.ParseInt(vals["burst_limit"], 10, 64); err == nil {
						budget.BurstLimitPerMin = bl
					}
					if bv, ok := vals["byok"]; ok {
						budget.BYOKEnabled = bv == "1"
					}
				}

				skipMonthly := 0
				if isBYOKInvocation {
					skipMonthly = 1
				}
				monthKey := fmt.Sprintf("quota:token:month:%s:%s", workspaceID.String(), now.Format("2006-01"))
				minKey := fmt.Sprintf("quota:token:min:%s:%s", workspaceID.String(), now.Format("200601021504"))
				res, scriptErr := consumeTokenQuotaScript.Run(ctx, l.rdb, []string{monthKey, minKey},
					requestedTokens, budget.MonthlyTokenLimit, budget.BurstLimitPerMin,
					int64((45 * 24 * time.Hour).Seconds()), int64((2 * time.Minute).Seconds()), skipMonthly,
				).Int64Slice()
				cancel()

				if scriptErr == nil && len(res) == 4 {
					l.failureCount = 0
					l.circuitOpenUntil = time.Time{}
					budget.UsedThisMonth = res[2]
					budget.UsedThisMinute = res[3]
					if res[0] == 1 {
						return nil
					}
					if res[1] == 2 {
						return fmt.Errorf("workspace burst rate limit exceeded (%d/%d tokens/min); wait 60 seconds",
							res[3]+requestedTokens, budget.BurstLimitPerMin)
					}
					return fmt.Errorf("workspace monthly token quota exhausted (%d/%d tokens); upgrade plan or configure BYOK",
						res[2]+requestedTokens, budget.MonthlyTokenLimit)
				}

				l.failureCount++
				if l.failureCount >= budgetFailureThreshold {
					l.circuitOpenUntil = now.Add(budgetCircuitCooldown)
				}
				errCause := scriptErr
				if errCause == nil {
					errCause = fmt.Errorf("malformed token budget script response length=%d", len(res))
				}
				if l.failClosed && !isBYOKInvocation {
					return fmt.Errorf("token budget store unavailable (fail-closed): %w", errCause)
				}
				slog.Warn("TokenBudgetLimiter Redis unavailable; falling back to local bucket", "workspace_id", workspaceID, "error", errCause)
			}
		}
	}

	// 1. Reset 1-minute burst window if elapsed
	if now.Sub(budget.LastMinuteWindow) >= time.Minute {
		budget.UsedThisMinute = 0
		budget.LastMinuteWindow = now
	}

	// 2. Reset monthly window if month rolled over
	if now.Month() != budget.LastMonthWindow.Month() || now.Year() != budget.LastMonthWindow.Year() {
		budget.UsedThisMonth = 0
		budget.LastMonthWindow = now
	}

	// 3. Check Burst Cap (Applies to both BYOK and Platform tokens to prevent runaway loops)
	if budget.BurstLimitPerMin > 0 && (budget.UsedThisMinute+requestedTokens) > budget.BurstLimitPerMin {
		return fmt.Errorf("workspace burst rate limit exceeded (%d/%d tokens/min); wait 60 seconds",
			budget.UsedThisMinute+requestedTokens, budget.BurstLimitPerMin)
	}

	// 4. Check Monthly Hard Cap
	// Only bypass platform monthly allowance when this invocation actually uses BYOK.
	if !isBYOKInvocation {
		if budget.MonthlyTokenLimit > 0 && (budget.UsedThisMonth+requestedTokens) > budget.MonthlyTokenLimit {
			return fmt.Errorf("workspace monthly token quota exhausted (%d/%d tokens); upgrade plan or configure BYOK",
				budget.UsedThisMonth+requestedTokens, budget.MonthlyTokenLimit)
		}
		budget.UsedThisMonth += requestedTokens
	}

	// 5. Track minute burst
	budget.UsedThisMinute += requestedTokens

	return nil
}

// GetUsage retrieves current consumption metrics for a workspace.
func (l *TokenBudgetLimiter) GetUsage(workspaceID uuid.UUID) (usedMonth, maxMonth, usedMin, maxMin int64, exists bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.budgets[workspaceID]
	if !ok {
		return 0, 0, 0, 0, false
	}
	return b.UsedThisMonth, b.MonthlyTokenLimit, b.UsedThisMinute, b.BurstLimitPerMin, true
}

// GetQuotaSnapshot returns a full real-time snapshot of the tenant's token quota and BYOK status.
func (l *TokenBudgetLimiter) GetQuotaSnapshot(workspaceID uuid.UUID) (QuotaSnapshot, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.budgets[workspaceID]
	if !ok {
		return QuotaSnapshot{
			WorkspaceID: workspaceID,
		}, false
	}

	remaining := b.MonthlyTokenLimit - b.UsedThisMonth
	if remaining < 0 {
		remaining = 0
	}
	pctUsed := 0.0
	if b.MonthlyTokenLimit > 0 {
		pctUsed = (float64(b.UsedThisMonth) / float64(b.MonthlyTokenLimit)) * 100.0
	}

	isExhausted := !b.BYOKEnabled && b.MonthlyTokenLimit > 0 && b.UsedThisMonth >= b.MonthlyTokenLimit

	return QuotaSnapshot{
		WorkspaceID:       b.WorkspaceID,
		BYOKEnabled:       b.BYOKEnabled,
		MonthlyTokenLimit: b.MonthlyTokenLimit,
		UsedThisMonth:     b.UsedThisMonth,
		RemainingMonth:    remaining,
		PercentUsed:       pctUsed,
		BurstLimitPerMin:  b.BurstLimitPerMin,
		UsedThisMinute:    b.UsedThisMinute,
		IsExhausted:       isExhausted,
	}, true
}

const (
	PreflightCharsPerToken        = 4
	PreflightMinOutputReserve     = 2048
	PreflightOutputReservePercent = 0.15
)

// AssertPromptFitsContext verifies that the input prompt does not exceed the model context window,
// reserving at least 15% (min 2048 tokens) for model reasoning and structured JSON output.
func AssertPromptFitsContext(prompt string, contextWindowTokens int) error {
	if contextWindowTokens <= 0 {
		return nil
	}

	promptChars := len(prompt)
	estimatedPromptTokens := (promptChars + PreflightCharsPerToken - 1) / PreflightCharsPerToken

	outputReserve := int(float64(contextWindowTokens) * PreflightOutputReservePercent)
	if outputReserve < PreflightMinOutputReserve {
		outputReserve = PreflightMinOutputReserve
	}

	if estimatedPromptTokens+outputReserve > contextWindowTokens {
		return fmt.Errorf("prompt exceeds context window: estimated %d prompt tokens + %d output reserve > %d max context tokens",
			estimatedPromptTokens, outputReserve, contextWindowTokens)
	}

	return nil
}
