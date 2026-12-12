package e2b_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/pkg/models"
)

// TestE2BLiveEndToEnd exercises the real E2B API and envd ConnectRPC execution
// when E2B_LIVE_TEST=true is explicitly set.
func TestE2BLiveEndToEnd(t *testing.T) {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("E2B_LIVE_TEST")), "true") {
		t.Skip("set E2B_LIVE_TEST=true to run live E2B microVM verification")
	}

	_ = godotenv.Load("../../../.env")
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

	inst, err := provider.CreateSandboxWithRepo(ctx, sandbox.CreateSandboxParams{
		CloneURL: "https://github.com/octocat/Hello-World.git",
		Branch:   "master",
		Platform: models.ProviderGitHub,
	})
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo failed: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		if derr := inst.Cleanup(cleanCtx); derr != nil {
			t.Errorf("Cleanup failed: %v", derr)
		}
	})

	ident, ok := inst.(sandbox.RemoteSandboxIdentity)
	if !ok || ident.ExternalSandboxID() == "" {
		t.Fatalf("expected non-empty ExternalSandboxID, got %#v", inst)
	}
	t.Logf("Provisioned live E2B sandboxID=%s tier=%s repoDir=%s", ident.ExternalSandboxID(), inst.GetTier(), inst.GetRepoDir())

	res, err := inst.Run(ctx, "pwd && git log -1 --oneline && ls -la", nil, 20*time.Second)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("Run exited %d: stderr=%s", res.ExitCode, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "/home/user/repo") || !strings.Contains(res.Stdout, "README") {
		t.Fatalf("unexpected Run stdout:\n%s", res.Stdout)
	}
	t.Logf("Run stdout:\n%s", strings.TrimSpace(res.Stdout))

	if err := inst.WriteFile("scandrix_probe.txt", []byte("e2b-connectrpc-ok\n")); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	// Read back directly via remote cat to verify WriteFile actually wrote inside the microVM.
	catRes, err := inst.Run(ctx, "cat /home/user/repo/scandrix_probe.txt", nil, 15*time.Second)
	if err != nil {
		t.Fatalf("remote cat failed: %v", err)
	}
	if catRes.ExitCode != 0 || catRes.Stdout != "e2b-connectrpc-ok\n" {
		t.Fatalf("remote file mismatch: exit=%d stdout=%q stderr=%q", catRes.ExitCode, catRes.Stdout, catRes.Stderr)
	}

	netRes, err := inst.Run(ctx, "curl -sS --max-time 2 http://10.0.0.1/ >/dev/null 2>&1 && echo PRIVATE_REACHABLE || echo PRIVATE_BLOCKED", nil, 10*time.Second)
	if err != nil {
		t.Fatalf("network check Run failed: %v", err)
	}
	if strings.TrimSpace(netRes.Stdout) != "PRIVATE_BLOCKED" {
		t.Fatalf("expected RFC1918 10.0.0.1 to be blocked by denyOut, got %q", netRes.Stdout)
	}
	t.Logf("Egress denyOut check (10.0.0.1): %s", strings.TrimSpace(netRes.Stdout))
}
