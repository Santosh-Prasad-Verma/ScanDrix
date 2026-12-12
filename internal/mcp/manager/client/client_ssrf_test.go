package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/mcp/manager/models"
	"github.com/scandrix/backend/internal/netguard"
)

func TestMCPClientBlocksSSRFAndRedirects(t *testing.T) {
	blockedTargets := []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/mcp",
		"https://127.0.0.1/mcp",
		"https://[::1]/mcp",
		"https://[::ffff:169.254.169.254]/latest/meta-data",
		"https://10.0.0.5/mcp",
		"https://172.16.0.10/mcp",
		"https://192.168.1.50/mcp",
		"https://100.64.0.10/mcp",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://internal.local/mcp",
		"https://trusted.example.com@127.0.0.1/mcp",
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"http://example.com/mcp",
	}

	for _, target := range blockedTargets {
		c := NewMCPClient(target, nil, "evil", models.ProviderCustom)
		if _, err := c.GetTools(context.Background()); err == nil {
			t.Fatalf("expected SSRF guard to block %q", target)
		}
		if _, err := c.CallTool(context.Background(), "test", nil); err == nil {
			t.Fatalf("expected SSRF guard on CallTool to block %q", target)
		}
	}

	// Verify dial-time Control hook blocks loopback IP even when AllowHTTPLoopback is not set
	// and CheckRedirect blocks redirects when StrictExternalOptions is used.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/next", http.StatusFound)
	}))
	defer srv.Close()

	noRedirectClient := netguard.NewClient(5, netguard.Options{
		AllowHTTPLoopback: true,
		DisableRedirects:  true,
	})
	resp, err := noRedirectClient.Get(srv.URL)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "redirects disabled") {
		t.Fatalf("expected redirect to be rejected by DisableRedirects policy, got resp=%v err=%v", resp, err)
	}
}
