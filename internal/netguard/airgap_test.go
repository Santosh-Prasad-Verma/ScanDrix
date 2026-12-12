package netguard_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/scandrix/backend/internal/netguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAirgapEgressGuard_BlocksPublicSaaSAndAllowsSelfHostedAllowlist(t *testing.T) {
	// Disabled by default
	t.Setenv("SCANDRIX_AIRGAPPED_MODE", "false")
	t.Setenv("SCANDRIX_EGRESS_ALLOWLIST", "")
	require.NoError(t, netguard.ValidateAirgapURL("https://api.openai.com/v1/chat/completions"))

	// Enabled with empty allowlist fails closed everywhere
	t.Setenv("SCANDRIX_AIRGAPPED_MODE", "true")
	require.Error(t, netguard.ValidateAirgapURL("https://llm.internal:8000/v1"))

	// Enabled with explicit allowlist permits self-hosted endpoints and blocks SaaS endpoints
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("SCANDRIX_EGRESS_ALLOWLIST", "llm.internal:8000,*.vpc.local,"+srv.URL)
	require.NoError(t, netguard.ValidateAirgapURL("https://llm.internal:8000/v1/completions"))
	require.NoError(t, netguard.ValidateAirgapURL("https://s3.vpc.local/bucket"))
	require.Error(t, netguard.ValidateAirgapURL("https://api.openai.com/v1/chat/completions"))
	require.Error(t, netguard.ValidateAirgapURL("https://api.anthropic.com/v1/messages"))
	require.Error(t, netguard.ValidateAirgapURL("https://api.e2b.dev/sandboxes"))

	client := netguard.NewAirgapSafeClient(5)
	resp, err := client.Get(srv.URL)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	_, err = client.Get("https://api.openai.com/v1/models")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "airgap egress guard")
}
