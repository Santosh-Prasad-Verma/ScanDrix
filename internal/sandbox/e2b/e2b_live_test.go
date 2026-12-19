package e2b_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
)

// TestE2BLiveEndToEnd exercises the real E2B API and envd ConnectRPC execution
// when E2B_LIVE_TEST=true is explicitly set.
func TestE2BLiveEndToEnd(t *testing.T) {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("E2B_LIVE_TEST")), "true") {
		t.Skip("set E2B_LIVE_TEST=true to run live E2B microVM verification")
	}

	apiKey := strings.TrimSpace(os.Getenv("E2B_API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("API_E2B_KEY"))
	}
	if apiKey == "" {
		t.Fatal("E2B_API_KEY (or API_E2B_KEY) must be set when E2B_LIVE_TEST=true")
	}

	endpoint := strings.TrimSpace(os.Getenv("E2B_ENDPOINT"))
	if endpoint == "" {
		endpoint = "https://api.e2b.dev"
	}
	templateID := strings.TrimSpace(os.Getenv("E2B_LIVE_TEST_TEMPLATE"))
	if templateID == "" {
		templateID = "base"
	}

	provider := e2b.NewE2BProvider(e2b.Config{
		APIKey:     apiKey,
		Endpoint:   endpoint,
		TemplateID: templateID,
		DefaultTTL: 2 * time.Minute,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Exercise P0-03 hardened create (BuildCreateSandboxRequest + PolicyGuardTransport) +
	// P0-04 Pre-Flight (positive control + IPv4/DNS/IPv6 blocked) -> envd 49983 -> MMDS -> DELETE.
	inst, err := provider.ProvisionSandbox(ctx, sandbox.CreateSandboxParams{
		SandboxMetadata: map[string]string{
			"stage": "smoke-test",
		},
	})
	if err != nil {
		t.Fatalf("ProvisionSandbox failed: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		if derr := inst.Cleanup(cleanCtx); derr != nil {
			t.Errorf("Cleanup failed: %v", derr)
		}
	})

	sbxID := inst.ExternalSandboxID()
	if sbxID == "" {
		t.Fatalf("expected non-empty ExternalSandboxID, got %#v", inst)
	}
	t.Logf("Provisioned live E2B sandboxID=%s tier=%s repoDir=%s (Pre-Flight PASSED)", sbxID, inst.GetTier(), inst.GetRepoDir())

	if err := inst.WriteFile("scandrix_probe.txt", []byte("e2b-connectrpc-ok\n")); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Execute inside /home/user/repo (created by WriteFile) via envd 49983 Process/Start.
	res, err := inst.Run(ctx, "pwd && id -un && cat /home/user/repo/scandrix_probe.txt", nil, 20*time.Second)
	if err != nil {
		t.Fatalf("envd 49983 Run failed: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "e2b-connectrpc-ok\n") {
		t.Fatalf("envd Run mismatch: exit=%d stdout=%q stderr=%s", res.ExitCode, res.Stdout, res.Stderr)
	}
	t.Logf("envd 49983 stdout:\n%s", strings.TrimSpace(res.Stdout))

	if err := e2b.RunMMDSBaselineCheck(ctx, inst, sbxID, templateID); err != nil {
		t.Fatalf("RunMMDSBaselineCheck failed: %v", err)
	}
	t.Logf("MMDS baseline verified for sandboxID=%s", sbxID)

	// Prove P0-03 GET /v2/sandboxes?state=running,paused through PolicyGuardTransport
	// observes our newly created sandbox before cleanup.
	listedIDs, err := provider.ListRunningOrPaused(ctx)
	if err != nil {
		t.Fatalf("ListRunningOrPaused failed: %v", err)
	}
	foundInList := false
	for _, id := range listedIDs {
		if id == sbxID {
			foundInList = true
			break
		}
	}
	if !foundInList {
		t.Fatalf("expected sandboxID=%s in GET /v2/sandboxes?state=running,paused, got %v", sbxID, listedIDs)
	}

	// Prove unauthenticated inbound request to guest port is denied with HTTP 403.
	sbxDomain := inst.Domain()
	inboundURL := "https://18080-" + sbxID + "." + sbxDomain + "/"
	if err := e2b.CheckInboundGuestPortDenied(ctx, inboundURL); err != nil {
		t.Fatalf("CheckInboundGuestPortDenied failed: %v", err)
	}
	t.Logf("GET /v2/sandboxes?state=running,paused & inbound 403 verified at %s", inboundURL)
}
