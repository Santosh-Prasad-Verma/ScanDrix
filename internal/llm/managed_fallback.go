// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package llm

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/telemetry"
)

// ShouldCascadeCandidate reports whether a failure on the current provider/model
// candidate should trigger automatic failover to the next configured provider in
// a multi-provider fallback chain. Unlike ShouldFailover (which preserves single-slot
// backoff behavior for RateLimit), candidate cascading fails over on both
// CategoryQuotaExceeded and CategoryRateLimit (429) as well as transient/auth/not-found errors.
func ShouldCascadeCandidate(classified ClassifiedError) bool {
	return ShouldFailover(classified) || classified.Category == CategoryRateLimit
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
	if req.BYOKConfig != nil {
		if slot := byok.ResolveDefaultSlot(req.BYOKConfig); IsBYOKSlotConfigured(slot) {
			return true
		}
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
		dedupKey := strings.ToLower(string(s.Provider) + "|" + strings.TrimRight(s.BaseURL, "/") + "|" + s.Model)
		if _, ok := seen[dedupKey]; ok {
			return
		}
		seen[dedupKey] = struct{}{}
		candidates = append(candidates, s)
	}

	customerPinned := requestHasCustomerPin(req)

	// When a loopback test/stub endpoint is bound directly on the Gateway without explicit
	// multi-provider keys, keep resolution isolated to that loopback primary slot.
	if !customerPinned && isLoopbackGatewayBaseURL(g.openAIBaseURL) &&
		g.mistralKey == "" && g.geminiKey == "" && g.groqKey == "" &&
		g.openrouterKey == "" && g.deepseekKey == "" && g.cohereKey == "" && g.anthropicKey == "" {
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
			return nil, errors.New("no configured BYOK model slot available")
		}
		return candidates, nil
	}

	// Managed / Free Trial flow:
	// Build keys snapshot from env + explicit Gateway options (without hardcoding secrets).
	keys := byok.LoadEnvProviderKeys(byok.EnvProviderKeys{
		MistralKey:    g.mistralKey,
		GeminiKey:     g.geminiKey,
		GroqKey:       g.groqKey,
		OpenRouterKey: g.openrouterKey,
		OpenAIKey:     g.openAIKey,
		OpenAIURL:     g.openAIBaseURL,
		DeepSeekKey:   g.deepseekKey,
		CohereKey:     g.cohereKey,
		AnthropicKey:  g.anthropicKey,
		FallbackChain: g.openrouterModels,
	})

	// Explicit custom request URL/Model override (e.g. test harness) always runs first.
	explicitReq := strings.TrimSpace(req.Model) != "" || strings.TrimSpace(req.BaseURL) != ""
	preferMistralFirst := !explicitReq && keys.MistralKey != "" && (req.IsTrial || keys.TrialModel != "" || strings.TrimSpace(req.Model) == "")

	if explicitReq && primary != nil {
		addCandidate(primary)
	}

	// When preferMistralFirst is active, append Mistral-first managed chain BEFORE generic primary
	// (so trial/default reviews run Mistral first, then fall back to primary/env default & backups).
	if preferMistralFirst {
		for _, c := range byok.BuildManagedCandidateChain(keys, req.Model, true) {
			addCandidate(c)
		}
	}

	if primary != nil {
		addCandidate(primary)
	}

	if !preferMistralFirst {
		for _, c := range byok.BuildManagedCandidateChain(keys, req.Model, false) {
			addCandidate(c)
		}
	}

	// Also honor OpenAI fallback models passed cleanly via WithOpenAIModels / WithOpenRouterModels.
	for _, m := range g.openAIModels {
		if slot := byok.ResolveManagedCandidateForModel(keys, m); slot != nil {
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

	var lastErr error
	for i, slot := range eligible {
		if err := ctx.Err(); err != nil {
			return zero, nil, err
		}
		res, err := fn(ctx, slot)
		if err == nil {
			usedFallback := i > 0 || slot.UsedFallback
			telemetry.GetMetrics().RecordLLMAttempt(string(slot.Provider), slot.Model, usedFallback, "ok")
			if i > 0 {
				slog.Info("LLM request succeeded via automatic provider fallback",
					"operation", operation,
					"attempt", i+1,
					"provider", string(slot.Provider),
					"model", slot.Model,
				)
			}
			return res, slot, nil
		}
		lastErr = err
		telemetry.GetMetrics().RecordLLMAttempt(string(slot.Provider), slot.Model, i > 0 || slot.UsedFallback, "error")
		classified := ClassifyLLMError(err, 0)
		hasNext := i+1 < len(eligible)
		if hasNext && ShouldCascadeCandidate(classified) {
			slog.Warn("LLM candidate failed; cascading to fallback provider",
				"operation", operation,
				"failed_provider", string(slot.Provider),
				"failed_model", slot.Model,
				"category", string(classified.Category),
				"next_provider", string(eligible[i+1].Provider),
				"next_model", eligible[i+1].Model,
				"error", err.Error(),
			)
			continue
		}
		return zero, slot, err
	}
	if lastErr != nil {
		return zero, nil, lastErr
	}
	return zero, nil, errors.New("no eligible LLM candidates available")
}
