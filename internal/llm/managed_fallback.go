package llm

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/telemetry"
)

// CredentialHealthTracker tracks per-credential cooldown windows across calls so
// exhausted, rate-limited, or invalid API keys are skipped immediately without wasting
// latency on repeated doomed attempts while healthy backup keys continue serving cleanly.
type CredentialHealthTracker struct {
	mu       sync.RWMutex
	cooldown map[string]credentialFailureState
}

type credentialFailureState struct {
	until    time.Time
	category ErrorCategory
}

var defaultCredentialHealth = NewCredentialHealthTracker()

const (
	maxCooldownEntries               = 2048
	DefaultTotalFailoverBudget       = 4 * time.Minute
	DefaultChatFailoverBudget        = 90 * time.Second
	DefaultPerCandidateAttemptBudget = 90 * time.Second
)

// NewCredentialHealthTracker creates an isolated credential health tracker.
func NewCredentialHealthTracker() *CredentialHealthTracker {
	return &CredentialHealthTracker{
		cooldown: make(map[string]credentialFailureState),
	}
}

func credentialHealthKey(slot *byok.NormalizedModel) string {
	if slot == nil {
		return ""
	}
	fp := byok.CredentialFingerprint(slot.APIKey)
	if fp == "" {
		fp = byok.CredentialFingerprint(slot.AWSBearerToken + "|" + slot.AWSAccessKeyID + "|" + slot.VertexLocation)
	}
	return strings.ToLower(string(slot.Provider) + "|" + strings.TrimRight(slot.BaseURL, "/") + "|" + fp)
}

func credentialModelHealthKey(slot *byok.NormalizedModel) string {
	if slot == nil {
		return ""
	}
	fp := byok.CredentialFingerprint(slot.APIKey)
	if fp == "" {
		fp = byok.CredentialFingerprint(slot.AWSBearerToken + "|" + slot.AWSAccessKeyID + "|" + slot.VertexLocation)
	}
	return strings.ToLower(string(slot.Provider) + "|" + strings.TrimRight(slot.BaseURL, "/") + "|" + strings.TrimSpace(slot.Model) + "|" + fp)
}

func cooldownDurationForCategory(cat ErrorCategory) time.Duration {
	switch cat {
	case CategoryQuotaExceeded, CategoryAuthInvalid, CategoryModelAccessDenied, CategoryModelNotFound:
		return 15 * time.Minute
	case CategoryRateLimit:
		return 45 * time.Second
	case CategoryTransient:
		return 15 * time.Second
	default:
		return 0
	}
}

func isAccountWideCredentialFailure(slot *byok.NormalizedModel, classified ClassifiedError) bool {
	switch classified.Category {
	case CategoryAuthInvalid:
		return true
	case CategoryQuotaExceeded:
		// Google Gemini enforces free-tier quota per model slug (HTTP 429 RESOURCE_EXHAUSTED);
		// cooling down only (model, key) allows healthy models on the same Gemini key to proceed.
		// Billing/account-wide HTTP 402 (e.g., Mistral/OpenAI) still cools down the entire key.
		if slot != nil && slot.Provider == byok.ProviderGoogleGemini && classified.HTTPStatus != http.StatusPaymentRequired {
			return false
		}
		return true
	default:
		return false
	}
}

// IsHealthy returns false if the given slot's API key (account-wide) or (model, key) pair is in cooldown.
func (t *CredentialHealthTracker) IsHealthy(slot *byok.NormalizedModel) bool {
	if t == nil || slot == nil {
		return true
	}
	now := time.Now()
	acctKey := credentialHealthKey(slot)
	modelKey := credentialModelHealthKey(slot)
	t.mu.RLock()
	if acctKey != "" {
		if st, ok := t.cooldown[acctKey]; ok && now.Before(st.until) {
			t.mu.RUnlock()
			return false
		}
	}
	if modelKey != "" {
		if st, ok := t.cooldown[modelKey]; ok && now.Before(st.until) {
			t.mu.RUnlock()
			return false
		}
	}
	t.mu.RUnlock()
	return true
}

// RecordFailure places either the whole credential (auth/billing errors) or the (model, key) pair in cooldown.
func (t *CredentialHealthTracker) RecordFailure(slot *byok.NormalizedModel, classified ClassifiedError) {
	if t == nil || slot == nil {
		return
	}
	ttl := cooldownDurationForCategory(classified.Category)
	if ttl <= 0 {
		return
	}
	key := credentialModelHealthKey(slot)
	if isAccountWideCredentialFailure(slot, classified) {
		key = credentialHealthKey(slot)
	}
	if key == "" {
		return
	}
	now := time.Now()
	t.mu.Lock()
	t.pruneCooldownLocked(now)
	t.cooldown[key] = credentialFailureState{
		until:    now.Add(ttl),
		category: classified.Category,
	}
	t.mu.Unlock()
}

func (t *CredentialHealthTracker) pruneCooldownLocked(now time.Time) {
	for k, st := range t.cooldown {
		if !now.Before(st.until) {
			delete(t.cooldown, k)
		}
	}
	if len(t.cooldown) < maxCooldownEntries {
		return
	}
	var oldestKey string
	var oldestUntil time.Time
	first := true
	for k, st := range t.cooldown {
		if first || st.until.Before(oldestUntil) {
			oldestKey = k
			oldestUntil = st.until
			first = false
		}
	}
	if oldestKey != "" {
		delete(t.cooldown, oldestKey)
	}
}

// RecordSuccess clears any active account-wide or model-scoped cooldown entry when a credential succeeds.
func (t *CredentialHealthTracker) RecordSuccess(slot *byok.NormalizedModel) {
	if t == nil || slot == nil {
		return
	}
	acctKey := credentialHealthKey(slot)
	modelKey := credentialModelHealthKey(slot)
	if acctKey == "" && modelKey == "" {
		return
	}
	t.mu.Lock()
	if acctKey != "" {
		delete(t.cooldown, acctKey)
	}
	if modelKey != "" {
		delete(t.cooldown, modelKey)
	}
	t.mu.Unlock()
}

// Reset clears all tracked cooldowns (used by tests or manual credential rotation).
func (t *CredentialHealthTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.cooldown = make(map[string]credentialFailureState)
	t.mu.Unlock()
}

// ShouldCascadeCandidate reports whether a failure on the current provider/model
// candidate should trigger automatic failover to the next configured provider in
// a multi-provider fallback chain. Unlike ShouldFailover (which preserves single-slot
// backoff behavior for RateLimit), candidate cascading fails over on both
// CategoryQuotaExceeded and CategoryRateLimit (429) as well as transient/auth/not-found errors.
func ShouldCascadeCandidate(classified ClassifiedError) bool {
	return ShouldFailover(classified) || classified.Category == CategoryRateLimit
}

func hasCustomerBYOKConfig(cfg *byok.BYOKConfig) bool {
	if cfg == nil || len(cfg.Models) == 0 {
		return false
	}
	if len(cfg.Credentials) == 0 {
		return true
	}
	credsByID := make(map[string]byok.BYOKCredential, len(cfg.Credentials))
	for _, cred := range cfg.Credentials {
		credsByID[cred.ID] = cred
	}
	for _, model := range cfg.Models {
		cred, ok := credsByID[model.CredentialID]
		if !ok || !cred.IsManaged {
			return true
		}
	}
	return false
}

func requestHasCustomerPin(req ReviewRequest) bool {
	if req.BYOKCustomEndpoint != "" ||
		req.BYOKOpenRouterKey != "" ||
		req.BYOKAnthropicKey != "" ||
		req.BYOKOpenAIKey != "" ||
		req.BYOKGeminiKey != "" ||
		req.BYOKDeepSeekKey != "" {
		return true
	}
	if hasCustomerBYOKConfig(req.BYOKConfig) {
		return true
	}
	return false
}

func isLoopbackGatewayBaseURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(u, "http://127.0.0.1") ||
		strings.HasPrefix(u, "http://localhost") ||
		strings.HasPrefix(u, "http://[::1]")
}

// ResolveReviewSlotCandidates returns the ordered list of provider/model slots to try
// for a review request. For trial/managed requests without customer BYOK pins, Mistral
// is prioritized first (when MISTRAL_API_KEY is configured) and backed by an ordered
// multi-provider fallback chain across Gemini, Groq, OpenRouter, OpenAI, DeepSeek, and Cohere.
func (g *Gateway) ResolveReviewSlotCandidates(req ReviewRequest) ([]*byok.NormalizedModel, error) {
	primary, primaryErr := g.ResolveReviewSlot(req)

	var candidates []*byok.NormalizedModel
	seen := make(map[string]struct{})
	addCandidate := func(s *byok.NormalizedModel) {
		if s == nil || strings.TrimSpace(s.Model) == "" {
			return
		}
		if s.APIKey == "" && s.BaseURL == "" && s.AWSBearerToken == "" && s.AWSAccessKeyID == "" {
			return
		}
		dedupKey := strings.ToLower(
			string(s.Provider) + "|" +
				strings.TrimRight(s.BaseURL, "/") + "|" +
				s.Model + "|" +
				byok.CredentialFingerprint(s.APIKey),
		)
		if _, ok := seen[dedupKey]; ok {
			return
		}
		seen[dedupKey] = struct{}{}
		copySlot := *s
		candidates = append(candidates, &copySlot)
	}

	customerPinned := requestHasCustomerPin(req)
	if req.RequireBYOK && !customerPinned {
		return nil, errors.New("BYOK_REQUIRED: configure a workspace AI provider API key or upgrade to ScanDrix Teams")
	}

	// When a loopback test/stub endpoint is bound directly on the Gateway without explicit
	// multi-provider keys, keep resolution isolated to that loopback primary slot.
	if !customerPinned && isLoopbackGatewayBaseURL(g.openAIBaseURL) &&
		g.mistralKey == "" && len(g.mistralKeys) == 0 &&
		g.geminiKey == "" && len(g.geminiKeys) == 0 &&
		g.groqKey == "" && len(g.groqKeys) == 0 &&
		g.openrouterKey == "" && len(g.openrouterKeys) == 0 &&
		g.deepseekKey == "" &&
		g.cohereKey == "" && len(g.cohereKeys) == 0 &&
		g.neonToken == "" &&
		g.anthropicKey == "" {
		if primary != nil {
			addCandidate(primary)
			return candidates, nil
		}
	}

	// For customer BYOK configurations, honor the customer's primary and configured BYOK fallback only.
	if customerPinned {
		if primary != nil {
			addCandidate(primary)
			if primary.Fallback != nil && primary.Fallback.Model != "" {
				fb := &byok.NormalizedModel{
					Provider:           byok.BYOKProvider(primary.Fallback.Provider),
					Model:              primary.Fallback.Model,
					APIKey:             primary.Fallback.APIKey,
					BaseURL:            primary.Fallback.BaseURL,
					VertexLocation:     primary.VertexLocation,
					AWSAccessKeyID:     primary.AWSAccessKeyID,
					AWSSecretAccessKey: primary.AWSSecretAccessKey,
					AWSRegion:          primary.AWSRegion,
					AWSBearerToken:     primary.AWSBearerToken,
					UsedFallback:       true,
				}
				addCandidate(fb)
			}
		}
		if len(candidates) == 0 {
			if primaryErr != nil {
				return nil, primaryErr
			}
			if hasCustomerBYOKConfig(req.BYOKConfig) {
				return nil, errors.New("configured BYOK provider key could not be decrypted or resolved; re-save your API key in Settings -> AI providers")
			}
			return nil, errors.New("no configured BYOK model slot available")
		}
		return candidates, nil
	}

	// Managed / Free Trial flow:
	// Build multi-key snapshot from env + explicit Gateway options (without hardcoding secrets).
	keys := byok.LoadEnvProviderKeys(byok.EnvProviderKeys{
		MistralKey:           g.mistralKey,
		MistralKeys:          g.mistralKeys,
		GeminiKey:            g.geminiKey,
		GeminiKeys:           g.geminiKeys,
		GroqKey:              g.groqKey,
		GroqKeys:             g.groqKeys,
		OpenRouterKey:        g.openrouterKey,
		OpenRouterKeys:       g.openrouterKeys,
		OpenAIKey:            g.openAIKey,
		OpenAIURL:            g.openAIBaseURL,
		DeepSeekKey:          g.deepseekKey,
		CohereKey:            g.cohereKey,
		CohereKeys:           g.cohereKeys,
		RequestyKeys:         g.requestyKeys,
		CloudflareAITokens:   g.cloudflareAITokens,
		CloudflareAccountID:  g.cloudflareAccountID,
		NeonAIGatewayBaseURL: g.neonBaseURL,
		NeonAIGatewayToken:   g.neonToken,
		NeonAIGatewayModel:   g.neonModel,
		AnthropicKey:         g.anthropicKey,
		FallbackChain:        g.openrouterModels,
	})

	// Explicit custom request URL/Model override (e.g. test harness) always runs first.
	trimmedReqModel := strings.TrimSpace(req.Model)
	explicitReq := (trimmedReqModel != "" && !strings.EqualFold(trimmedReqModel, "auto")) || strings.TrimSpace(req.BaseURL) != ""
	hasReviewTiers := len(keys.MistralKeys) > 0 || len(keys.GeminiKeys) > 0 || len(keys.GroqKeys) > 0

	if explicitReq && primary != nil {
		addCandidate(primary)
	}

	if hasReviewTiers {
		// Code review strict order: Mistral (all keys) -> Gemini (all keys) -> Groq (all keys) -> backups
		for _, c := range byok.BuildManagedCandidateChain(keys, trimmedReqModel, true) {
			addCandidate(c)
		}
		if primary != nil {
			addCandidate(primary)
		}
	} else {
		if primary != nil {
			addCandidate(primary)
		}
		for _, c := range byok.BuildManagedCandidateChain(keys, trimmedReqModel, false) {
			addCandidate(c)
		}
	}

	// Also honor OpenAI fallback models passed cleanly via WithOpenAIModels / WithOpenRouterModels.
	for _, m := range g.openAIModels {
		for _, slot := range byok.ResolveManagedCandidatesForModel(keys, m) {
			addCandidate(slot)
		}
	}

	if len(candidates) == 0 {
		if primaryErr != nil {
			return nil, primaryErr
		}
		return nil, errors.New("no active model slot or managed environment configuration available")
	}

	return candidates, nil
}

// ResolveChatSlotCandidates returns the ordered failover chain for interactive chat:
// Cloudflare Workers AI -> OpenRouter (nvidia/nemotron-3-ultra-550b-a55b:free) -> Requesty -> Cohere
// backed by all code-review keys/providers as final safety net.
func (g *Gateway) ResolveChatSlotCandidates(modelName string) ([]*byok.NormalizedModel, error) {
	if isLoopbackGatewayBaseURL(g.openAIBaseURL) &&
		g.mistralKey == "" && len(g.mistralKeys) == 0 &&
		g.geminiKey == "" && len(g.geminiKeys) == 0 &&
		g.groqKey == "" && len(g.groqKeys) == 0 &&
		g.openrouterKey == "" && len(g.openrouterKeys) == 0 &&
		g.cohereKey == "" && len(g.cohereKeys) == 0 &&
		len(g.cloudflareAITokens) == 0 && len(g.requestyKeys) == 0 && g.neonToken == "" {
		if def := g.resolveDefaultSlot(); IsBYOKSlotConfigured(def) {
			return []*byok.NormalizedModel{def}, nil
		}
	}

	keys := byok.LoadEnvProviderKeys(byok.EnvProviderKeys{
		MistralKey:           g.mistralKey,
		MistralKeys:          g.mistralKeys,
		GeminiKey:            g.geminiKey,
		GeminiKeys:           g.geminiKeys,
		GroqKey:              g.groqKey,
		GroqKeys:             g.groqKeys,
		OpenRouterKey:        g.openrouterKey,
		OpenRouterKeys:       g.openrouterKeys,
		OpenAIKey:            g.openAIKey,
		OpenAIURL:            g.openAIBaseURL,
		DeepSeekKey:          g.deepseekKey,
		CohereKey:            g.cohereKey,
		CohereKeys:           g.cohereKeys,
		RequestyKeys:         g.requestyKeys,
		CloudflareAITokens:   g.cloudflareAITokens,
		CloudflareAccountID:  g.cloudflareAccountID,
		NeonAIGatewayBaseURL: g.neonBaseURL,
		NeonAIGatewayToken:   g.neonToken,
		NeonAIGatewayModel:   g.neonModel,
		AnthropicKey:         g.anthropicKey,
		FallbackChain:        g.openrouterModels,
	})

	candidates := byok.BuildChatCandidateChain(keys, modelName)
	seen := make(map[string]struct{}, len(candidates)+2)
	var out []*byok.NormalizedModel
	add := func(s *byok.NormalizedModel) {
		if !IsBYOKSlotConfigured(s) {
			return
		}
		k := strings.ToLower(string(s.Provider) + "|" + strings.TrimRight(s.BaseURL, "/") + "|" + s.Model + "|" + byok.CredentialFingerprint(s.APIKey))
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		copySlot := *s
		out = append(out, &copySlot)
	}
	for _, c := range candidates {
		add(c)
	}
	if def := g.resolveDefaultSlot(); IsBYOKSlotConfigured(def) {
		add(def)
	}
	if len(out) == 0 {
		return nil, errors.New("no eligible chat LLM candidates configured")
	}
	return out, nil
}

// filterCandidatesBySovereignty filters slots through EnforceSovereigntyPolicy.
// If at least one candidate complies, non-compliant backups are skipped cleanly.
// If all candidates are rejected, returns the first sovereignty violation error.
func filterCandidatesBySovereignty(candidates []*byok.NormalizedModel, policy *SovereigntyPolicy) ([]*byok.NormalizedModel, error) {
	if policy == nil {
		return candidates, nil
	}
	var allowed []*byok.NormalizedModel
	var firstErr error
	for _, c := range candidates {
		if err := EnforceSovereigntyPolicy(c, policy); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		allowed = append(allowed, c)
	}
	if len(allowed) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return allowed, nil
}

// executeWithCandidateFallback runs fn across candidates until one succeeds or a non-cascading error occurs.
func executeWithCandidateFallback[T any](
	ctx context.Context,
	candidates []*byok.NormalizedModel,
	policy *SovereigntyPolicy,
	operation string,
	fn func(ctx context.Context, slot *byok.NormalizedModel) (T, error),
) (T, *byok.NormalizedModel, error) {
	var zero T
	eligible, sovErr := filterCandidatesBySovereignty(candidates, policy)
	if sovErr != nil {
		return zero, nil, sovErr
	}

	totalBudget := DefaultTotalFailoverBudget
	if strings.Contains(strings.ToLower(operation), "chat") {
		totalBudget = DefaultChatFailoverBudget
	}
	var totalCancel context.CancelFunc
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		if time.Until(deadline) > totalBudget {
			ctx, totalCancel = context.WithTimeout(ctx, totalBudget)
			defer totalCancel()
		}
	} else {
		ctx, totalCancel = context.WithTimeout(ctx, totalBudget)
		defer totalCancel()
	}

	// Order healthy credentials first, keeping cooled-down credentials at the tail as a final fallback.
	healthy := make([]*byok.NormalizedModel, 0, len(eligible))
	cooled := make([]*byok.NormalizedModel, 0, len(eligible))
	for _, slot := range eligible {
		if defaultCredentialHealth.IsHealthy(slot) {
			healthy = append(healthy, slot)
		} else {
			cooled = append(cooled, slot)
		}
	}
	ordered := make([]*byok.NormalizedModel, 0, len(eligible))
	ordered = append(ordered, healthy...)
	ordered = append(ordered, cooled...)

	sessionExhaustedAccount := make(map[string]bool)
	sessionExhaustedModel := make(map[string]bool)
	isSessionExhausted := func(s *byok.NormalizedModel) bool {
		if k := credentialHealthKey(s); k != "" && sessionExhaustedAccount[k] {
			return true
		}
		if mk := credentialModelHealthKey(s); mk != "" && sessionExhaustedModel[mk] {
			return true
		}
		return false
	}

	var lastErr error
	attemptsMade := 0
	for i, slot := range ordered {
		if err := ctx.Err(); err != nil {
			return zero, nil, err
		}
		if isSessionExhausted(slot) {
			continue
		}
		attemptSlot := *slot
		if i > 0 || attemptsMade > 0 {
			attemptSlot.UsedFallback = true
		}
		attemptsMade++
		attemptCtx, attemptCancel := context.WithTimeout(ctx, DefaultPerCandidateAttemptBudget)
		res, err := fn(attemptCtx, &attemptSlot)
		attemptTimedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		attemptCancel()
		if err == nil {
			defaultCredentialHealth.RecordSuccess(&attemptSlot)
			telemetry.GetMetrics().RecordLLMAttempt(string(attemptSlot.Provider), attemptSlot.Model, attemptSlot.UsedFallback, "ok")
			if attemptSlot.UsedFallback {
				slog.Info("LLM request succeeded via automatic key/provider fallback",
					"operation", operation,
					"attempt", attemptsMade,
					"provider", string(attemptSlot.Provider),
					"model", attemptSlot.Model,
				)
			}
			return res, &attemptSlot, nil
		}
		lastErr = err
		telemetry.GetMetrics().RecordLLMAttempt(string(attemptSlot.Provider), attemptSlot.Model, attemptSlot.UsedFallback, "error")
		classified := ClassifyLLMError(err, 0, string(attemptSlot.Provider))
		canCascadeOnAttemptTimeout := ctx.Err() == nil && (attemptTimedOut ||
			(classified.Category == CategoryAbortTimeout &&
				!strings.Contains(strings.ToLower(err.Error()), "[hard-timeout]") &&
				!strings.Contains(strings.ToLower(err.Error()), "cancel") &&
				!strings.Contains(strings.ToLower(err.Error()), "abort")))
		if canCascadeOnAttemptTimeout && classified.Category == CategoryAbortTimeout {
			defaultCredentialHealth.RecordFailure(&attemptSlot, ClassifiedError{Category: CategoryTransient})
		} else {
			defaultCredentialHealth.RecordFailure(&attemptSlot, classified)
		}

		if isAccountWideCredentialFailure(&attemptSlot, classified) {
			if acctKey := credentialHealthKey(&attemptSlot); acctKey != "" {
				sessionExhaustedAccount[acctKey] = true
			}
		} else if classified.Category == CategoryRateLimit ||
			classified.Category == CategoryQuotaExceeded ||
			classified.Category == CategoryModelNotFound ||
			classified.Category == CategoryModelAccessDenied ||
			canCascadeOnAttemptTimeout {
			if modelKey := credentialModelHealthKey(&attemptSlot); modelKey != "" {
				sessionExhaustedModel[modelKey] = true
			}
		}

		// Check if there is any remaining eligible candidate that isn't already known to be exhausted in this session
		hasNext := false
		var nextSlot *byok.NormalizedModel
		for j := i + 1; j < len(ordered); j++ {
			if !isSessionExhausted(ordered[j]) {
				hasNext = true
				nextSlot = ordered[j]
				break
			}
		}
		if hasNext && (ShouldCascadeCandidate(classified) || canCascadeOnAttemptTimeout) {
			slog.Warn("LLM candidate failed; cascading to fallback key/provider",
				"operation", operation,
				"failed_provider", string(attemptSlot.Provider),
				"failed_model", attemptSlot.Model,
				"category", string(classified.Category),
				"next_provider", string(nextSlot.Provider),
				"next_model", nextSlot.Model,
				"error", err.Error(),
			)
			continue
		}
		return zero, &attemptSlot, err
	}
	if lastErr != nil {
		return zero, nil, lastErr
	}
	return zero, nil, errors.New("no eligible LLM candidates available")
}
