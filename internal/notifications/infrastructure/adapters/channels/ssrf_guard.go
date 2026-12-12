package channels

import (
	"fmt"
	"net/http"

	"github.com/scandrix/backend/internal/netguard"
)

func defaultChannelNetguardOptions() netguard.Options {
	return netguard.Options{
		BlockPrivateNetworks: true,
	}
}

func newGuardedHTTPClient(opts netguard.Options) *http.Client {
	if opts.MaxResponseBytes == 0 {
		opts.MaxResponseBytes = netguard.DefaultMaxErrorBodyBytes
	}
	return netguard.NewClient(10, opts)
}

func validateTargetURL(rawURL string, opts netguard.Options) error {
	if _, err := netguard.Validate(rawURL, opts); err != nil {
		return fmt.Errorf("outbound webhook target blocked by security policy: %w", err)
	}
	return nil
}
