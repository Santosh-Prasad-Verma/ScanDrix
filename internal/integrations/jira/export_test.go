package jira

import (
	"testing"

	"github.com/scandrix/backend/internal/netguard"
)

// AllowLoopbackForTest enables loopback HTTP requests exclusively within Go test binaries.
func (c *Client) AllowLoopbackForTest(t testing.TB) {
	t.Helper()
	c.allowLoopback = true
	c.httpClient = netguard.NewClient(15, netguard.Options{
		AllowHTTPLoopback: true,
	})
}
