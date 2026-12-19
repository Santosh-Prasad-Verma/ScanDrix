package lease

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	// HobbyMaxConcurrentSlots caps concurrent microVMs on E2B Hobby (8 of 10-20 slots).
	HobbyMaxConcurrentSlots = 8
	// ProMaxConcurrentSlots caps concurrent microVMs on E2B Pro (80 of 100 slots).
	ProMaxConcurrentSlots = 80
	// DefaultMaxWorkspaceSlots caps concurrent microVMs per tenant workspace.
	DefaultMaxWorkspaceSlots = 5
	// DefaultSlotTTL matches sum(VM-A 900s + VM-B 900s) + 90s margin so SIGKILLed workers self-heal.
	DefaultSlotTTL       = 31*time.Minute + 30*time.Second
	DefaultSlotTTLMargin = 90 * time.Second
)

var (
	// ErrSemaphoreUnavailable indicates Redis coordination failed or is unconfigured (fail closed: 0 VMs).
	ErrSemaphoreUnavailable = errors.New("sandbox redis semaphore unavailable")
	// ErrGlobalSlotsExhausted indicates the plan's global concurrent slot limit has been reached.
	ErrGlobalSlotsExhausted = errors.New("sandbox global concurrency slots exhausted")
	// ErrWorkspaceSlotsExhausted indicates the single-workspace concurrency limit has been reached.
	ErrWorkspaceSlotsExhausted = errors.New("sandbox workspace concurrency slots exhausted")
)

// SemaphoreConfig configures global (Hobby/Pro) and per-workspace concurrency caps.
type SemaphoreConfig struct {
	Plan              string
	MaxGlobalSlots    int
	MaxWorkspaceSlots int
	SlotTTL           time.Duration
	KeyPrefix         string
	Environment       string
}

// SlotLease represents an acquired 1-slot Redis concurrency lease held for a single PR job.
type SlotLease struct {
	Token        string
	WorkspaceID  string
	GlobalKey    string
	WorkspaceKey string
	TokenKey     string
	ExpiresAt    time.Time
}

// ResolvePlanSlotLimit resolves the global concurrent sandbox cap from E2B_PLAN and optional override.
func ResolvePlanSlotLimit(plan string, override int) int {
	if override > 0 {
		return override
	}
	if strings.EqualFold(strings.TrimSpace(plan), "pro") {
		return ProMaxConcurrentSlots
	}
	return HobbyMaxConcurrentSlots
}

// SemaphoreConfigFromConfig derives a hardened SemaphoreConfig from application configuration.
func SemaphoreConfigFromConfig(cfg *config.Config) SemaphoreConfig {
	out := SemaphoreConfig{
		Plan:              "hobby",
		MaxGlobalSlots:    HobbyMaxConcurrentSlots,
		MaxWorkspaceSlots: DefaultMaxWorkspaceSlots,
		SlotTTL:           DefaultSlotTTL,
		Environment:       "development",
	}
	if cfg == nil {
		return out
	}
	if p := strings.TrimSpace(cfg.E2BPlan); p != "" {
		out.Plan = strings.ToLower(p)
	}
	out.MaxGlobalSlots = ResolvePlanSlotLimit(out.Plan, cfg.SandboxMaxConcurrentSlots)
	if cfg.SandboxMaxWorkspaceSlots > 0 {
		out.MaxWorkspaceSlots = cfg.SandboxMaxWorkspaceSlots
	}
	if cfg.SandboxSlotTTLSec > 0 {
		out.SlotTTL = time.Duration(cfg.SandboxSlotTTLSec) * time.Second
	}
	if env := strings.TrimSpace(string(cfg.Environment)); env != "" {
		out.Environment = strings.ToLower(env)
	}
	return out
}

// RedisSandboxSemaphore enforces atomic global and per-workspace 1-slot concurrency limits in Redis.
type RedisSandboxSemaphore struct {
	rdb redis.UniversalClient
	cfg SemaphoreConfig
}

var acquireSlotLua = redis.NewScript(`
local globalKey = KEYS[1]
local wsKey = KEYS[2]
local tokPrefix = ARGV[1]
local tok = ARGV[2]
local nowMs = tonumber(ARGV[3])
local expireMs = tonumber(ARGV[4])
local ttlMs = tonumber(ARGV[5])
local maxGlobal = tonumber(ARGV[6])
local maxWs = tonumber(ARGV[7])
local checkWs = tonumber(ARGV[8])
local wsID = ARGV[9]

local function pruneSet(zkey)
	redis.call('ZREMRANGEBYSCORE', zkey, '-inf', nowMs)
	local members = redis.call('ZRANGE', zkey, 0, -1)
	for _, m in ipairs(members) do
		if redis.call('EXISTS', tokPrefix .. m) == 0 then
			redis.call('ZREM', zkey, m)
		end
	end
	return redis.call('ZCARD', zkey)
end

local gCount = pruneSet(globalKey)
if gCount >= maxGlobal then
	return {-1, gCount, 0}
end

local wCount = 0
if checkWs == 1 then
	wCount = pruneSet(wsKey)
	if wCount >= maxWs then
		return {-2, gCount, wCount}
	end
end

local keyTTL = math.max(ttlMs * 2, 60000)
redis.call('SET', tokPrefix .. tok, wsID, 'PX', ttlMs)
redis.call('ZADD', globalKey, expireMs, tok)
redis.call('PEXPIRE', globalKey, keyTTL)
if checkWs == 1 then
	redis.call('ZADD', wsKey, expireMs, tok)
	redis.call('PEXPIRE', wsKey, keyTTL)
end

return {1, gCount + 1, wCount + 1}
`)

var releaseSlotLua = redis.NewScript(`
local globalKey = KEYS[1]
local wsKey = KEYS[2]
local tokKey = KEYS[3]
local tok = ARGV[1]
local checkWs = tonumber(ARGV[2])

redis.call('DEL', tokKey)
redis.call('ZREM', globalKey, tok)
if checkWs == 1 then
	redis.call('ZREM', wsKey, tok)
end
return redis.call('ZCARD', globalKey)
`)

// NewRedisSandboxSemaphore initializes a fail-closed Redis semaphore for sandbox slot accounting.
func NewRedisSandboxSemaphore(rdb redis.UniversalClient, cfg SemaphoreConfig) *RedisSandboxSemaphore {
	cfg.MaxGlobalSlots = ResolvePlanSlotLimit(cfg.Plan, cfg.MaxGlobalSlots)
	if cfg.MaxWorkspaceSlots <= 0 {
		cfg.MaxWorkspaceSlots = DefaultMaxWorkspaceSlots
	}
	if cfg.SlotTTL <= 0 {
		cfg.SlotTTL = DefaultSlotTTL
	}
	prefix := strings.TrimRight(strings.TrimSpace(cfg.KeyPrefix), ":")
	if prefix == "" {
		env := strings.ToLower(strings.TrimSpace(cfg.Environment))
		if env == "" {
			env = "default"
		}
		prefix = "scandrix:sandbox:sem:" + env
	}
	cfg.KeyPrefix = prefix

	return &RedisSandboxSemaphore{
		rdb: rdb,
		cfg: cfg,
	}
}

// DefaultSlotTTL returns the configured default lease slot expiration duration.
func (s *RedisSandboxSemaphore) DefaultSlotTTL() time.Duration {
	if s == nil || s.cfg.SlotTTL <= 0 {
		return DefaultSlotTTL
	}
	return s.cfg.SlotTTL
}

// MaxGlobalSlots returns the configured global concurrent slot ceiling (8 Hobby / 80 Pro).
func (s *RedisSandboxSemaphore) MaxGlobalSlots() int {
	if s == nil {
		return 0
	}
	return s.cfg.MaxGlobalSlots
}

// MaxWorkspaceSlots returns the configured single-workspace concurrent slot ceiling.
func (s *RedisSandboxSemaphore) MaxWorkspaceSlots() int {
	if s == nil {
		return 0
	}
	return s.cfg.MaxWorkspaceSlots
}

// AcquireSlot atomically reserves 1 global + 1 workspace concurrency slot in Redis.
// Any Redis connection/execution failure fails closed with ErrSemaphoreUnavailable.
func (s *RedisSandboxSemaphore) AcquireSlot(ctx context.Context, workspaceID string, ttl time.Duration) (*SlotLease, error) {
	if s == nil || s.rdb == nil {
		telemetry.GetMetrics().RecordRedisSemaphoreError("AcquireSlot_nil_redis", ErrSemaphoreUnavailable)
		return nil, fmt.Errorf("%w: redis client is nil (0 VMs permitted)", ErrSemaphoreUnavailable)
	}
	if ttl <= 0 {
		ttl = s.cfg.SlotTTL
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs < 1 {
		ttlMs = 1
	}

	now := time.Now().UTC()
	nowMs := now.UnixMilli()
	expireMs := nowMs + ttlMs

	tok := uuid.NewString()
	tokPrefix := s.cfg.KeyPrefix + ":tok:"
	globalKey := s.cfg.KeyPrefix + ":global"

	cleanWS := strings.ToLower(strings.TrimSpace(workspaceID))
	checkWS := 0
	wsKey := s.cfg.KeyPrefix + ":ws:none"
	if cleanWS != "" {
		checkWS = 1
		wsKey = s.cfg.KeyPrefix + ":ws:" + cleanWS
	}

	rawRes, err := acquireSlotLua.Run(
		ctx,
		s.rdb,
		[]string{globalKey, wsKey},
		tokPrefix,
		tok,
		strconv.FormatInt(nowMs, 10),
		strconv.FormatInt(expireMs, 10),
		strconv.FormatInt(ttlMs, 10),
		s.cfg.MaxGlobalSlots,
		s.cfg.MaxWorkspaceSlots,
		checkWS,
		cleanWS,
	).Result()
	if err != nil {
		telemetry.GetMetrics().RecordRedisSemaphoreError("AcquireSlot", err)
		return nil, fmt.Errorf("%w: %v", ErrSemaphoreUnavailable, err)
	}

	vals, ok := rawRes.([]any)
	if !ok || len(vals) < 1 {
		telemetry.GetMetrics().RecordRedisSemaphoreError("AcquireSlot_bad_response", ErrSemaphoreUnavailable)
		return nil, fmt.Errorf("%w: unexpected lua semaphore response %T", ErrSemaphoreUnavailable, rawRes)
	}
	code, _ := toInt64(vals[0])
	switch code {
	case 1:
		if len(vals) >= 2 {
			if gActive, ok := toInt64(vals[1]); ok {
				telemetry.GetMetrics().UpdateSandboxSlotOccupancy(clampInt64ToInt(gActive), s.cfg.MaxGlobalSlots)
			}
		}
		return &SlotLease{
			Token:        tok,
			WorkspaceID:  cleanWS,
			GlobalKey:    globalKey,
			WorkspaceKey: wsKey,
			TokenKey:     tokPrefix + tok,
			ExpiresAt:    now.Add(ttl),
		}, nil
	case -1:
		if len(vals) >= 2 {
			if gActive, ok := toInt64(vals[1]); ok {
				telemetry.GetMetrics().UpdateSandboxSlotOccupancy(clampInt64ToInt(gActive), s.cfg.MaxGlobalSlots)
			}
		}
		return nil, fmt.Errorf("%w: global cap %d/%d reached", ErrGlobalSlotsExhausted, s.cfg.MaxGlobalSlots, s.cfg.MaxGlobalSlots)
	case -2:
		if len(vals) >= 2 {
			if gActive, ok := toInt64(vals[1]); ok {
				telemetry.GetMetrics().UpdateSandboxSlotOccupancy(clampInt64ToInt(gActive), s.cfg.MaxGlobalSlots)
			}
		}
		return nil, fmt.Errorf("%w: workspace %s cap %d/%d reached", ErrWorkspaceSlotsExhausted, cleanWS, s.cfg.MaxWorkspaceSlots, s.cfg.MaxWorkspaceSlots)
	default:
		telemetry.GetMetrics().RecordRedisSemaphoreError("AcquireSlot_bad_code", ErrSemaphoreUnavailable)
		return nil, fmt.Errorf("%w: unrecognized semaphore code %d", ErrSemaphoreUnavailable, code)
	}
}

// ReleaseSlot frees a previously acquired Redis slot immediately upon sandbox release/failure.
func (s *RedisSandboxSemaphore) ReleaseSlot(ctx context.Context, slot *SlotLease) error {
	if s == nil || s.rdb == nil || slot == nil || slot.Token == "" {
		return nil
	}
	checkWS := 0
	if slot.WorkspaceID != "" {
		checkWS = 1
	}
	res, err := releaseSlotLua.Run(
		ctx,
		s.rdb,
		[]string{slot.GlobalKey, slot.WorkspaceKey, slot.TokenKey},
		slot.Token,
		checkWS,
	).Result()
	if err != nil {
		telemetry.GetMetrics().RecordRedisSemaphoreError("ReleaseSlot", err)
		return err
	}
	if rem, ok := toInt64(res); ok {
		telemetry.GetMetrics().UpdateSandboxSlotOccupancy(clampInt64ToInt(rem), s.cfg.MaxGlobalSlots)
	}
	return nil
}

func clampInt64ToInt(v int64) int {
	if v < 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(v)
}

func toInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case int:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(t, 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}
