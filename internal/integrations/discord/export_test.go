package discord

import (
	"testing"

	"github.com/scandrix/backend/internal/netguard"
)

// AllowLoopbackForTest enables loopback HTTP requests exclusively within Go test binaries.
func (n *Notifier) AllowLoopbackForTest(t testing.TB) {
	t.Helper()
	n.allowLoopback = true
	n.httpClient = netguard.NewClient(10, netguard.Options{
		AllowHTTPLoopback: true,
	})
}
