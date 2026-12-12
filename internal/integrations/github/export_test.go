package github

import (
	"testing"

	"github.com/scandrix/backend/internal/netguard"
)

// AllowLoopbackForTest enables loopback HTTP requests exclusively within Go test binaries.
func (c *Client) AllowLoopbackForTest(t testing.TB) {
	t.Helper()
	c.httpClient = netguard.NewClient(30, netguard.Options{
		AllowHTTPLoopback: true,
	})
}
