package pm

import (
	"testing"

	"github.com/scandrix/backend/internal/netguard"
)

// AllowLoopbackForTest enables loopback HTTP requests exclusively within Go test binaries.
func AllowLoopbackForTest(t testing.TB, adapter PMAdapter) {
	t.Helper()
	client := netguard.NewClient(30, netguard.Options{
		AllowHTTPLoopback: true,
	})
	switch a := adapter.(type) {
	case *JiraAdapter:
		a.allowLoopback = true
		a.httpClient = client
	case *AzureBoardsAdapter:
		a.allowLoopback = true
		a.httpClient = client
	case *LinearAdapter:
		a.httpClient = client
	}
}
