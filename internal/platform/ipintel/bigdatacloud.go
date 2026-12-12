package ipintel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/netguard"
)

const (
	defaultBigDataCloudBaseURL = "https://api-bdc.net/data"
	ipIntelCacheTTL            = 1 * time.Hour
)

// BigDataCloudConfig configures BigDataCloud IP Geolocation & Hazard intelligence.
type BigDataCloudConfig struct {
	APIKey       string
	BaseURL      string
	BlockTor     bool
	BlockHosting bool
}

// Assessment holds geolocation, EU residency, ASN, and abuse-risk flags returned for a client IP.
type Assessment struct {
	IP                string   `json:"ip"`
	CountryCode       string   `json:"country_code,omitempty"`
	CountryName       string   `json:"country_name,omitempty"`
	IsEuropeanUnion   bool     `json:"is_european_union"`
	ASN               int      `json:"asn,omitempty"`
	ASName            string   `json:"as_name,omitempty"`
	IsHosting         bool     `json:"is_hosting"`
	IsTor             bool     `json:"is_tor"`
	IsVPN             bool     `json:"is_vpn"`
	IsProxy           bool     `json:"is_proxy"`
	IsSpamhausDrop    bool     `json:"is_spamhaus_drop"`
	HostingLikelihood int      `json:"hosting_likelihood,omitempty"`
	RiskReasons       []string `json:"risk_reasons,omitempty"`
	Blocked           bool     `json:"blocked"`
}

// BigDataCloudClient queries BigDataCloud's /ip-geolocation-full endpoint with SSRF/airgap checks,
// optional Redis caching, and strict redaction so API keys never leak in error messages.
type BigDataCloudClient struct {
	cfg           BigDataCloudConfig
	httpClient    *http.Client
	cache         *cache.Client
	allowLoopback bool
}

// NewBigDataCloudClient initializes a BigDataCloud client with SSRF-guarded HTTP (3s timeout).
func NewBigDataCloudClient(cfg BigDataCloudConfig) *BigDataCloudClient {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBigDataCloudBaseURL
	}
	return &BigDataCloudClient{
		cfg: cfg,
		httpClient: netguard.NewClient(3, netguard.Options{
			BlockPrivateNetworks: true,
		}),
	}
}

// NewBigDataCloudClientFromEnv constructs a BigDataCloud client from environment variables.
func NewBigDataCloudClientFromEnv() *BigDataCloudClient {
	blockTor := parseBoolDefault(os.Getenv("BIGDATACLOUD_BLOCK_TOR"), true)
	blockHosting := parseBoolDefault(os.Getenv("BIGDATACLOUD_BLOCK_HOSTING"), false)
	return NewBigDataCloudClient(BigDataCloudConfig{
		APIKey:       os.Getenv("BIGDATACLOUD_API_KEY"),
		BaseURL:      os.Getenv("BIGDATACLOUD_API_URL"),
		BlockTor:     blockTor,
		BlockHosting: blockHosting,
	})
}

// SetCacheClient attaches an optional Redis cache client to avoid repeat API lookups per IP.
func (c *BigDataCloudClient) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

// IsEnabled reports whether a BigDataCloud API key is configured.
func (c *BigDataCloudClient) IsEnabled() bool {
	return c != nil && strings.TrimSpace(c.cfg.APIKey) != ""
}

// AssessIP evaluates client IP risk signals and EU/country metadata via BigDataCloud.
// Unconfigured clients, private/loopback IPs, or air-gapped environments return (nil, nil) or a
// sanitized error without blocking local development.
func (c *BigDataCloudClient) AssessIP(ctx context.Context, rawIP string) (*Assessment, error) {
	if !c.IsEnabled() {
		return nil, nil
	}

	normalizedIP := normalizePublicIP(rawIP)
	if normalizedIP == "" {
		return nil, nil
	}

	if !c.allowLoopback && netguard.IsAirgappedMode() {
		if err := netguard.ValidateAirgapURL(c.cfg.BaseURL); err != nil {
			return nil, fmt.Errorf("bigdatacloud: blocked by air-gap policy: %w", err)
		}
	}

	cacheKey := ipCacheKey(normalizedIP)
	if c.cache != nil {
		if rawCached, err := c.cache.Get(ctx, cacheKey); err == nil && rawCached != "" {
			var cached Assessment
			if json.Unmarshal([]byte(rawCached), &cached) == nil {
				c.applyPolicy(&cached)
				return &cached, nil
			}
		}
	}

	endpoint := fmt.Sprintf("%s/ip-geolocation-full?ip=%s&localityLanguage=en&key=%s",
		c.cfg.BaseURL,
		url.QueryEscape(normalizedIP),
		url.QueryEscape(c.cfg.APIKey),
	)
	if _, err := netguard.Validate(endpoint, netguard.Options{
		AllowHTTPLoopback:    c.allowLoopback,
		BlockPrivateNetworks: !c.allowLoopback,
	}); err != nil {
		return nil, fmt.Errorf("bigdatacloud: endpoint blocked by SSRF policy: %s", redactAPIKey(err.Error(), c.cfg.APIKey))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("bigdatacloud: failed to build request")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("bigdatacloud: lookup request failed: %s", sanitizeTransportErr(err, c.cfg.APIKey))
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, errors.New("bigdatacloud: failed reading lookup response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("bigdatacloud: api returned status %d", resp.StatusCode)
	}

	var parsed struct {
		Country struct {
			IsoAlpha2       string `json:"isoAlpha2"`
			Name            string `json:"name"`
			IsEuropeanUnion bool   `json:"isEuropeanUnion"`
		} `json:"country"`
		Network struct {
			ASN    int    `json:"asn"`
			ASName string `json:"asName"`
		} `json:"network"`
		Hosting      bool `json:"hosting"`
		HazardReport struct {
			IsKnownAsTorServer bool `json:"isKnownAsTorServer"`
			IsKnownAsVpn       bool `json:"isKnownAsVpn"`
			IsKnownAsProxy     bool `json:"isKnownAsProxy"`
			IsSpamhausDrop     bool `json:"isSpamhausDrop"`
			IsSpamhausEdrop    bool `json:"isSpamhausEdrop"`
			IsSpamhausAsnDrop  bool `json:"isSpamhausAsnDrop"`
			IsBogon            bool `json:"isBogon"`
			IsHostingAsn       bool `json:"isHostingAsn"`
			HostingLikelihood  int  `json:"hostingLikelihood"`
		} `json:"hazardReport"`
	}
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		return nil, errors.New("bigdatacloud: failed parsing lookup response")
	}

	assessment := &Assessment{
		IP:                normalizedIP,
		CountryCode:       parsed.Country.IsoAlpha2,
		CountryName:       parsed.Country.Name,
		IsEuropeanUnion:   parsed.Country.IsEuropeanUnion,
		ASN:               parsed.Network.ASN,
		ASName:            parsed.Network.ASName,
		IsHosting:         parsed.Hosting || parsed.HazardReport.IsHostingAsn,
		IsTor:             parsed.HazardReport.IsKnownAsTorServer,
		IsVPN:             parsed.HazardReport.IsKnownAsVpn,
		IsProxy:           parsed.HazardReport.IsKnownAsProxy,
		IsSpamhausDrop:    parsed.HazardReport.IsSpamhausDrop || parsed.HazardReport.IsSpamhausEdrop || parsed.HazardReport.IsSpamhausAsnDrop || parsed.HazardReport.IsBogon,
		HostingLikelihood: parsed.HazardReport.HostingLikelihood,
	}
	c.applyPolicy(assessment)

	if c.cache != nil {
		if encoded, err := json.Marshal(assessment); err == nil {
			_ = c.cache.Set(ctx, cacheKey, string(encoded), ipIntelCacheTTL)
		}
	}

	return assessment, nil
}

func (c *BigDataCloudClient) applyPolicy(a *Assessment) {
	if a == nil {
		return
	}
	var reasons []string
	blocked := false

	if a.IsTor {
		reasons = append(reasons, "tor_exit")
		if c.cfg.BlockTor {
			blocked = true
		}
	}
	if a.IsSpamhausDrop {
		reasons = append(reasons, "spamhaus_or_bogon")
		if c.cfg.BlockTor {
			blocked = true
		}
	}
	if a.IsVPN {
		reasons = append(reasons, "known_vpn")
		if c.cfg.BlockHosting {
			blocked = true
		}
	}
	if a.IsProxy {
		reasons = append(reasons, "known_proxy")
		if c.cfg.BlockHosting {
			blocked = true
		}
	}
	if a.IsHosting {
		reasons = append(reasons, "hosting_asn")
		if c.cfg.BlockHosting {
			blocked = true
		}
	}

	a.RiskReasons = reasons
	a.Blocked = blocked
}

func normalizePublicIP(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	ip := net.ParseIP(trimmed)
	if ip == nil {
		return ""
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return ""
	}
	return ip.String()
}

func ipCacheKey(ip string) string {
	sum := sha256.Sum256([]byte(ip))
	return "scandrix:v1:ipintel:" + hex.EncodeToString(sum[:12])
}

func redactAPIKey(msg, key string) string {
	if key == "" {
		return msg
	}
	escaped := url.QueryEscape(key)
	msg = strings.ReplaceAll(msg, key, "[REDACTED]")
	if escaped != key {
		msg = strings.ReplaceAll(msg, escaped, "[REDACTED]")
	}
	return msg
}

func sanitizeTransportErr(err error, apiKey string) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return redactAPIKey(urlErr.Err.Error(), apiKey)
	}
	return redactAPIKey(err.Error(), apiKey)
}

func parseBoolDefault(raw string, def bool) bool {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return def
	}
	b, err := strconv.ParseBool(s)
	if err != nil {
		return def
	}
	return b
}
