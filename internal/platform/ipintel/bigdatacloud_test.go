package ipintel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBigDataCloud_SkipsUnconfiguredAndPrivateIPs(t *testing.T) {
	unconfigured := NewBigDataCloudClient(BigDataCloudConfig{})
	assert.False(t, unconfigured.IsEnabled())
	res, err := unconfigured.AssessIP(context.Background(), "8.8.8.8")
	require.NoError(t, err)
	assert.Nil(t, res)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	configured := NewBigDataCloudClient(BigDataCloudConfig{
		APIKey:   "secret-bdc-key-123",
		BaseURL:  srv.URL,
		BlockTor: true,
	})
	configured.AllowLoopbackForTest(t)

	for _, skipIP := range []string{"", "127.0.0.1", "10.0.0.5", "192.168.1.25", "::1", "invalid-ip"} {
		res, err := configured.AssessIP(context.Background(), skipIP)
		require.NoError(t, err)
		assert.Nil(t, res)
	}
	assert.Zero(t, hits.Load(), "private/loopback/invalid IPs must never query remote BigDataCloud API")
}

func TestBigDataCloud_ScoresTorHostingAndEUResidency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/ip-geolocation-full", r.URL.Path)
		assert.Equal(t, "secret-bdc-key-123", r.URL.Query().Get("key"))

		ip := r.URL.Query().Get("ip")
		w.Header().Set("Content-Type", "application/json")
		switch ip {
		case "198.51.100.10":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"country": map[string]any{"isoAlpha2": "DE", "name": "Germany", "isEuropeanUnion": true},
				"network": map[string]any{"asn": 12345, "asName": "Example-Tor-Exit"},
				"hosting": true,
				"hazardReport": map[string]any{
					"isKnownAsTorServer": true,
					"isHostingAsn":       true,
					"hostingLikelihood":  9,
				},
			})
		case "198.51.100.20":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"country": map[string]any{"isoAlpha2": "US", "name": "United States", "isEuropeanUnion": false},
				"network": map[string]any{"asn": 15169, "asName": "Cloud-Hosting"},
				"hosting": true,
				"hazardReport": map[string]any{
					"isKnownAsVpn":      true,
					"isHostingAsn":      true,
					"hostingLikelihood": 8,
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"country": map[string]any{"isoAlpha2": "FR", "name": "France", "isEuropeanUnion": true},
				"network": map[string]any{"asn": 3215, "asName": "Orange"},
				"hosting": false,
			})
		}
	}))
	defer srv.Close()

	// Default policy: BlockTor=true, BlockHosting=false
	client := NewBigDataCloudClient(BigDataCloudConfig{
		APIKey:       "secret-bdc-key-123",
		BaseURL:      srv.URL,
		BlockTor:     true,
		BlockHosting: false,
	})
	client.AllowLoopbackForTest(t)

	torRes, err := client.AssessIP(context.Background(), "198.51.100.10")
	require.NoError(t, err)
	assert.True(t, torRes.IsTor)
	assert.True(t, torRes.IsEuropeanUnion)
	assert.Equal(t, "DE", torRes.CountryCode)
	assert.True(t, torRes.Blocked)
	assert.Contains(t, torRes.RiskReasons, "tor_exit")

	vpnRes, err := client.AssessIP(context.Background(), "198.51.100.20")
	require.NoError(t, err)
	assert.True(t, vpnRes.IsVPN)
	assert.True(t, vpnRes.IsHosting)
	assert.False(t, vpnRes.Blocked, "hosting/VPN should not block unless BlockHosting=true")

	// Strict policy: BlockHosting=true
	strict := NewBigDataCloudClient(BigDataCloudConfig{
		APIKey:       "secret-bdc-key-123",
		BaseURL:      srv.URL,
		BlockTor:     true,
		BlockHosting: true,
	})
	strict.AllowLoopbackForTest(t)

	strictVPN, err := strict.AssessIP(context.Background(), "198.51.100.20")
	require.NoError(t, err)
	assert.True(t, strictVPN.Blocked)
	assert.Contains(t, strictVPN.RiskReasons, "known_vpn")
	assert.Contains(t, strictVPN.RiskReasons, "hosting_asn")
}

func TestBigDataCloud_ErrorNeverLeaksAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	srvURL := srv.URL
	srv.Close() // Force transport failure

	apiKey := "top-secret-bdc-token-xyz"
	client := NewBigDataCloudClient(BigDataCloudConfig{
		APIKey:   apiKey,
		BaseURL:  srvURL,
		BlockTor: true,
	})
	client.AllowLoopbackForTest(t)

	_, err := client.AssessIP(context.Background(), "198.51.100.55")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), apiKey)
}
