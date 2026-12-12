package zoho

import (
	"testing"

	"github.com/scandrix/backend/internal/netguard"
)

// AllowLoopbackForTest enables loopback HTTP requests exclusively within Go test binaries.
func (c *Client) AllowLoopbackForTest(t testing.TB) {
	t.Helper()
	c.allowLoopback = true
	if c.oauth != nil {
		c.oauth.allowLoopback = true
	}
	c.httpClient = netguard.NewClient(10, netguard.Options{
		AllowHTTPLoopback: true,
	})
}

// AllowLoopbackForTest enables loopback HTTP requests on DeskClient within Go test binaries.
func (c *DeskClient) AllowLoopbackForTest(t testing.TB) {
	t.Helper()
	c.allowLoopback = true
	if c.oauth != nil {
		c.oauth.allowLoopback = true
	}
	c.httpClient = netguard.NewClient(10, netguard.Options{
		AllowHTTPLoopback: true,
	})
}
