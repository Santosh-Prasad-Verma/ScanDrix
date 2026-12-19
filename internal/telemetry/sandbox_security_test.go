package telemetry

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestSandboxSecurityTelemetry_AllCountersAndAnomalies(t *testing.T) {
	m := GetMetrics()

	m.RecordSandboxPreFlightFailure("vm_boot", "PREFLIGHT_INFRA_FAILURE")
	m.RecordSandboxPreFlightRetry("recovered", "single host glitch")
	m.RecordSandboxPreFlightRetry("tripped_global_paused", "retry also failed")
	m.SetSandboxGlobalPaused(true)
	if got := testutil.ToFloat64(m.SandboxGlobalPaused); got != 1 {
		t.Fatalf("expected SandboxGlobalPaused=1, got %v", got)
	}
	m.SetSandboxGlobalPaused(false)

	m.RecordSandboxCanaryProbe("scandrix-static-vm", "mmds_drift", "instanceID mismatch")
	if got := testutil.ToFloat64(m.SandboxCanaryProbesTotal.WithLabelValues("scandrix-static-vm", "mmds_drift")); got < 1 {
		t.Fatalf("expected mmds_drift canary counter >= 1, got %v", got)
	}

	m.RecordSandboxHTTPGuardBlocked("method_path", "PUT", "/sandboxes/abc/network")
	if got := testutil.ToFloat64(m.SandboxHTTPGuardBlockedTotal.WithLabelValues("method_path")); got < 1 {
		t.Fatalf("expected HTTP guard counter >= 1, got %v", got)
	}

	// KMS rate anomaly triggers cleanly when exceeding 20/min for a single workspace.
	wsID := "ws-telemetry-anomaly-" + t.Name()
	fixedNow := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	prevClock := kmsWindowClock
	kmsWindowClock = func() time.Time { return fixedNow }
	defer func() { kmsWindowClock = prevClock }()

	for i := 0; i < KMSDecryptPerMinuteThreshold; i++ {
		if m.RecordKMSDecrypt(wsID, "integration_token", "ok") {
			t.Fatalf("unexpected anomaly at call %d (threshold %d)", i+1, KMSDecryptPerMinuteThreshold)
		}
	}
	if !m.RecordKMSDecrypt(wsID, "integration_token", "ok") {
		t.Fatalf("expected KMSTokenDecryptAnomaly at call %d", KMSDecryptPerMinuteThreshold+1)
	}
	if got := testutil.ToFloat64(m.KMSDecryptAnomaliesTotal.WithLabelValues("rate_exceeded_20_per_min")); got < 1 {
		t.Fatalf("expected rate anomaly counter >= 1, got %v", got)
	}

	m.RecordGitTokenRevokeFailure("github", "acme/widget", errors.New("http 500"))
	m.RecordRedisSemaphoreError("AcquireSlot", errors.New("redis down"))
	m.UpdateSandboxSlotOccupancy(7, 80)
	if got := testutil.ToFloat64(m.SandboxSlotsInUse); got != 7 {
		t.Fatalf("expected SandboxSlotsInUse=7, got %v", got)
	}
	m.RecordE2BAPIRequest("create", "429")
	if ratio := m.RecordE2BCreditUsage("hobby", 92, 100); ratio < 0.90 {
		t.Fatalf("expected ratio >= 0.90, got %v", ratio)
	}
	m.RecordWebhookHMACInvalid("github")
	m.RecordWebhookRateLimited("installation", "github")
	m.RecordEnclaveArchive("github", "skipped", "compressed_archive_exceeds_16777216_bytes", 0)
	m.RecordEnclaveArchive("github", "ok", "", 4096)
	m.RecordSandboxOrphanReaped("staging", "paused")
	if got := testutil.ToFloat64(m.SandboxEnclaveSkipsTotal.WithLabelValues("compressed_archive_exceeds_16777216_bytes")); got < 1 {
		t.Fatalf("expected enclave >16 MiB skip counter >= 1, got %v", got)
	}
}
