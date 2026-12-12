package ipintel

import (
	"testing"

	"github.com/scandrix/backend/internal/netguard"
)

// AllowLoopbackForTest enables loopback HTTP requests exclusively inside Go test binaries.
func (c *BigDataCloudClient) AllowLoopbackForTest(t testing.TB) {
	t.Helper()
	c.allowLoopback = true
	c.httpClient = netguard.NewClient(3, netguard.Options{
		AllowHTTPLoopback: true,
	})
}
