package telemetry

import (
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	// KMSDecryptPerMinuteThreshold triggers KMSTokenDecryptAnomaly when exceeded in a 60s window.
	KMSDecryptPerMinuteThreshold = 20
	kmsDecryptWindowDuration     = 60 * time.Second
)

var (
	kmsWindowMu    sync.Mutex
	kmsWindowByWS  = make(map[string][]time.Time)
	kmsWindowClock = func() time.Time { return time.Now().UTC() }
)

// RecordSandboxPreFlightFailure records a pre-flight or canary failure classification.
func (m *Metrics) RecordSandboxPreFlightFailure(stage, classification string) {
	if m == nil || m.SandboxPreFlightFailuresTotal == nil {
		return
	}
	m.SandboxPreFlightFailuresTotal.WithLabelValues(
		nonEmptyLabel(stage, "vm_boot"),
		nonEmptyLabel(classification, "unknown"),
	).Inc()
}

// RecordSandboxPreFlightRetry records single-host recovery vs cluster-wide pause and emits structured alert logs.
func (m *Metrics) RecordSandboxPreFlightRetry(outcome, reason string) {
	cleanOutcome := nonEmptyLabel(outcome, "recovered")
	if m != nil && m.SandboxPreFlightRetriesTotal != nil {
		m.SandboxPreFlightRetriesTotal.WithLabelValues(cleanOutcome).Inc()
	}
	if cleanOutcome == "tripped_global_paused" {
		slog.Error("SEV1_ALERT SandboxPreflightClusterPause",
			"alert", "SandboxPreflightClusterPause",
			"severity", "SEV-1",
			"reason", reason,
		)
	} else {
		slog.Warn("WARN SandboxPreflightSingleHostRetry",
			"alert", "SandboxPreflightSingleHostRetry",
			"severity", "WARN",
			"reason", reason,
		)
	}
}

// SetSandboxGlobalPaused updates the global kill-switch Prometheus gauge.
func (m *Metrics) SetSandboxGlobalPaused(paused bool) {
	if m == nil || m.SandboxGlobalPaused == nil {
		return
	}
	if paused {
		m.SandboxGlobalPaused.Set(1)
	} else {
		m.SandboxGlobalPaused.Set(0)
	}
}

// RecordSandboxCanaryProbe records recurring E2B canary outcomes and logs SEV-1 alerts on drift/leak.
func (m *Metrics) RecordSandboxCanaryProbe(template, status, detail string) {
	cleanTmpl := nonEmptyLabel(template, "default")
	cleanStatus := nonEmptyLabel(status, "pass")
	if m != nil && m.SandboxCanaryProbesTotal != nil {
		m.SandboxCanaryProbesTotal.WithLabelValues(cleanTmpl, cleanStatus).Inc()
	}
	if cleanStatus != "pass" {
		slog.Error("SEV1_ALERT SandboxCanaryLeakOrMMDSDrift",
			"alert", "SandboxCanaryLeakOrMMDSDrift",
			"severity", "SEV-1",
			"template", cleanTmpl,
			"status", cleanStatus,
			"detail", detail,
		)
	}
}

// RecordSandboxHTTPGuardBlocked increments guard block metrics and emits a SEV-1 structured log.
func (m *Metrics) RecordSandboxHTTPGuardBlocked(reason, method, path string) {
	cleanReason := nonEmptyLabel(reason, "policy_violation")
	if m != nil && m.SandboxHTTPGuardBlockedTotal != nil {
		m.SandboxHTTPGuardBlockedTotal.WithLabelValues(cleanReason).Inc()
	}
	slog.Error("SEV1_ALERT SandboxHTTPGuardOrBypassBlocked",
		"alert", "SandboxHTTPGuardOrBypassBlocked",
		"severity", "SEV-1",
		"reason", cleanReason,
		"method", method,
		"path", path,
	)
}

// RecordKMSDecrypt tracks tenant KMS envelope decryption calls and emits KMSTokenDecryptAnomaly
// alerts on revoked/mismatch errors or >20/min spike velocity per workspace.
func (m *Metrics) RecordKMSDecrypt(wsID, purpose, status string) bool {
	cleanPurpose := nonEmptyLabel(purpose, "unknown")
	cleanStatus := nonEmptyLabel(status, "ok")
	if m != nil && m.KMSDecryptCallsTotal != nil {
		m.KMSDecryptCallsTotal.WithLabelValues(cleanPurpose, cleanStatus).Inc()
	}

	anomalyReason := ""
	switch cleanStatus {
	case "revoked":
		anomalyReason = "cmk_revoked"
	case "mismatch":
		anomalyReason = "aad_context_mismatch"
	case "paused_workspace":
		anomalyReason = "decrypt_on_paused_workspace"
	}

	if ws := strings.ToLower(strings.TrimSpace(wsID)); ws != "" {
		now := kmsWindowClock()
		cutoff := now.Add(-kmsDecryptWindowDuration)
		kmsWindowMu.Lock()
		hits := kmsWindowByWS[ws]
		kept := hits[:0]
		for _, ts := range hits {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		kept = append(kept, now)
		kmsWindowByWS[ws] = kept
		windowCount := len(kept)
		kmsWindowMu.Unlock()

		if windowCount > KMSDecryptPerMinuteThreshold && anomalyReason == "" {
			anomalyReason = "rate_exceeded_20_per_min"
		}
	}

	if anomalyReason != "" {
		if m != nil && m.KMSDecryptAnomaliesTotal != nil {
			m.KMSDecryptAnomaliesTotal.WithLabelValues(anomalyReason).Inc()
		}
		slog.Error("SEV2_ALERT KMSTokenDecryptAnomaly",
			"alert", "KMSTokenDecryptAnomaly",
			"severity", "SEV-2",
			"workspace_id", wsID,
			"purpose", cleanPurpose,
			"reason", anomalyReason,
		)
		return true
	}
	return false
}

// RecordGitTokenRevokeFailure increments token revocation failure metrics and emits a SEV-2 alert log.
func (m *Metrics) RecordGitTokenRevokeFailure(provider, repo string, err error) {
	cleanProv := nonEmptyLabel(provider, "github")
	if m != nil && m.GitTokenRevokeFailuresTotal != nil {
		m.GitTokenRevokeFailuresTotal.WithLabelValues(cleanProv).Inc()
	}
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	slog.Error("SEV2_ALERT GitTokenRevocationFailed",
		"alert", "GitTokenRevocationFailed",
		"severity", "SEV-2",
		"provider", cleanProv,
		"repo", repo,
		"error", errStr,
	)
}

// RecordRedisSemaphoreError increments fail-closed Redis semaphore errors and logs SEV-2 alert.
func (m *Metrics) RecordRedisSemaphoreError(operation string, err error) {
	if m != nil && m.SandboxRedisSemaphoreErrorsTotal != nil {
		m.SandboxRedisSemaphoreErrorsTotal.Inc()
	}
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	slog.Error("SEV2_ALERT SandboxRedisOrE2BOutage",
		"alert", "SandboxRedisOrE2BOutage",
		"severity", "SEV-2",
		"component", "redis_semaphore",
		"operation", operation,
		"error", errStr,
	)
}

// UpdateSandboxSlotOccupancy refreshes active vs max sandbox slot gauges cleanly.
func (m *Metrics) UpdateSandboxSlotOccupancy(inUse, maxSlots int) {
	if m == nil {
		return
	}
	if inUse < 0 {
		inUse = 0
	}
	if m.SandboxSlotsInUse != nil {
		m.SandboxSlotsInUse.Set(float64(inUse))
	}
	if maxSlots > 0 && m.SandboxSlotsMax != nil {
		m.SandboxSlotsMax.Set(float64(maxSlots))
	}
}

// RecordE2BAPIRequest records management API calls (2xx, 429, 5xx, err).
func (m *Metrics) RecordE2BAPIRequest(operation, statusClass string) {
	cleanOp := nonEmptyLabel(operation, "create")
	cleanClass := nonEmptyLabel(statusClass, "ok")
	if m != nil && m.SandboxE2BAPIRequestsTotal != nil {
		m.SandboxE2BAPIRequestsTotal.WithLabelValues(cleanOp, cleanClass).Inc()
	}
	if cleanClass == "429" || cleanClass == "5xx" || cleanClass == "err" {
		slog.Warn("E2B API error/rate-limit observed",
			"alert", "SandboxRedisOrE2BOutage",
			"operation", cleanOp,
			"status_class", cleanClass,
		)
	}
}

// RecordE2BCreditUsage records E2B Hobby/Pro credit spend ratio and emits threshold alerts at 50/75/90%.
func (m *Metrics) RecordE2BCreditUsage(plan string, usedUSD, limitUSD float64) float64 {
	if limitUSD <= 0 {
		return 0
	}
	ratio := usedUSD / limitUSD
	if ratio < 0 {
		ratio = 0
	}
	if m != nil && m.SandboxE2BCreditUsedRatio != nil {
		m.SandboxE2BCreditUsedRatio.Set(ratio)
	}
	switch {
	case ratio >= 0.90:
		slog.Error("SEV1_ALERT E2BHobbyCreditThreshold",
			"alert", "E2BHobbyCreditThreshold",
			"severity", "SEV-1",
			"plan", plan,
			"used_usd", usedUSD,
			"limit_usd", limitUSD,
			"pct", int(ratio*100),
		)
	case ratio >= 0.75:
		slog.Error("SEV2_ALERT E2BHobbyCreditThreshold",
			"alert", "E2BHobbyCreditThreshold",
			"severity", "SEV-2",
			"plan", plan,
			"used_usd", usedUSD,
			"limit_usd", limitUSD,
			"pct", int(ratio*100),
		)
	case ratio >= 0.50:
		slog.Warn("WARN E2BHobbyCreditThreshold",
			"alert", "E2BHobbyCreditThreshold",
			"severity", "WARN",
			"plan", plan,
			"used_usd", usedUSD,
			"limit_usd", limitUSD,
			"pct", int(ratio*100),
		)
	}
	return ratio
}

// RecordWebhookHMACInvalid increments invalid signature metrics and logs structured alert signal.
func (m *Metrics) RecordWebhookHMACInvalid(provider string) {
	cleanProv := nonEmptyLabel(provider, "unknown")
	if m != nil && m.WebhookHMACInvalidTotal != nil {
		m.WebhookHMACInvalidTotal.WithLabelValues(cleanProv).Inc()
	}
	slog.Warn("WebhookHMACOrFloodSpike invalid signature rejected",
		"alert", "WebhookHMACOrFloodSpike",
		"reason", "hmac_invalid",
		"provider", cleanProv,
	)
}

// RecordWebhookRateLimited increments rate-limited webhook requests by scope (ip|installation).
func (m *Metrics) RecordWebhookRateLimited(scope, provider string) {
	cleanScope := nonEmptyLabel(scope, "ip")
	cleanProv := nonEmptyLabel(provider, "unknown")
	if m != nil && m.WebhookRateLimitedTotal != nil {
		m.WebhookRateLimitedTotal.WithLabelValues(cleanScope, cleanProv).Inc()
	}
	slog.Warn("WebhookHMACOrFloodSpike rate limit hit",
		"alert", "WebhookHMACOrFloodSpike",
		"reason", "rate_limited",
		"scope", cleanScope,
		"provider", cleanProv,
	)
}

// RecordEnclaveArchive records P0-11 clone enclave outcomes, >16 MiB skip reasons, and byte size histograms.
func (m *Metrics) RecordEnclaveArchive(provider, status, skipReason string, archiveBytes int64) {
	if m == nil {
		return
	}
	cleanProv := nonEmptyLabel(provider, "github")
	cleanStatus := nonEmptyLabel(status, "error")
	if m.SandboxEnclaveClonesTotal != nil {
		m.SandboxEnclaveClonesTotal.WithLabelValues(cleanProv, cleanStatus).Inc()
	}
	if cleanStatus == "skipped" && m.SandboxEnclaveSkipsTotal != nil {
		m.SandboxEnclaveSkipsTotal.WithLabelValues(nonEmptyLabel(skipReason, "unspecified")).Inc()
	}
	if archiveBytes > 0 && m.SandboxEnclaveArchiveBytes != nil {
		m.SandboxEnclaveArchiveBytes.Observe(float64(archiveBytes))
	}
}

// RecordSandboxOrphanReaped records orphaned/paused E2B sandboxes reaped per environment and state.
func (m *Metrics) RecordSandboxOrphanReaped(env, state string) {
	if m == nil || m.SandboxOrphansReapedTotal == nil {
		return
	}
	m.SandboxOrphansReapedTotal.WithLabelValues(
		nonEmptyLabel(env, "unknown"),
		nonEmptyLabel(state, "running"),
	).Inc()
}

func nonEmptyLabel(v, fallback string) string {
	trimmed := strings.ToLower(strings.TrimSpace(v))
	if trimmed == "" {
		return fallback
	}
	return trimmed
}
