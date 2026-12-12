package community

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestImporter_FetchAndValidateBlocksSSRF(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Spin up a local test server to prove private/loopback URLs are rejected
	// before making any network request.
	localHit := false
	localSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer localSrv.Close()

	imp := NewImporter()

	blockedTargets := []string{
		"http://169.254.169.254/latest/meta-data",
		"https://169.254.169.254/latest/meta-data",
		"http://127.0.0.1:8080/rules.json",
		"https://127.0.0.1:8443/rules.json",
		localSrv.URL + "/rules.json",
		"http://example.com/rules.yaml",
		"file:///etc/passwd",
		"https://localhost/rules.json",
	}

	for _, target := range blockedTargets {
		if _, err := imp.FetchAndValidate(ctx, target); err == nil {
			t.Fatalf("expected SSRF guard to block %q, got nil error", target)
		}
	}

	if localHit {
		t.Fatal("SSRF guard allowed outbound connection to local loopback test server")
	}
}
