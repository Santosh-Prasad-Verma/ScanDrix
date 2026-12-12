package orgparamusecases

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/security/kms"
)

var privateIPBlocks []*net.IPNet

func init() {
	cidrs := []string{
		"127.0.0.0/8",    // Loopback
		"10.0.0.0/8",     // RFC1918 Private
		"172.16.0.0/12",  // RFC1918 Private
		"192.168.0.0/16", // RFC1918 Private
		"169.254.0.0/16", // Link-local / Cloud Metadata (169.254.169.254)
		"100.64.0.0/10",  // Carrier-grade NAT
		"::1/128",        // IPv6 loopback
		"fc00::/7",       // IPv6 unique local
		"fe80::/10",      // IPv6 link-local
	}

	for _, cidr := range cidrs {
		_, block, err := net.ParseCIDR(cidr)
		if err == nil {
			privateIPBlocks = append(privateIPBlocks, block)
		}
	}
}

func embeddedIPv4FromIPv6(ip net.IP) net.IP {
	ip16 := ip.To16()
	if ip16 == nil || ip.To4() != nil {
		return nil
	}
	// IPv4-compatible (::a.b.c.d)
	allZeroPrefix := true
	for i := 0; i < 12; i++ {
		if ip16[i] != 0 {
			allZeroPrefix = false
			break
		}
	}
	if allZeroPrefix && (ip16[12] != 0 || ip16[13] != 0 || ip16[14] != 0 || ip16[15] > 1) {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
	}
	// NAT64 well-known prefix (64:ff9b::/96)
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
	}
	// 6to4 prefix (2002::/16 -> bytes 2..5)
	if ip16[0] == 0x20 && ip16[1] == 0x02 {
		return net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5])
	}
	// Teredo prefix (2001::/32 -> inverted bytes 12..15)
	if ip16[0] == 0x20 && ip16[1] == 0x01 && ip16[2] == 0x00 && ip16[3] == 0x00 {
		return net.IPv4(ip16[12]^0xff, ip16[13]^0xff, ip16[14]^0xff, ip16[15]^0xff)
	}
	return nil
}

func isRestrictedIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsPrivate() {
		return true
	}
	for _, block := range privateIPBlocks {
		if block.Contains(ip) {
			return true
		}
	}
	if embedded := embeddedIPv4FromIPv6(ip); embedded != nil {
		return isRestrictedIP(embedded)
	}
	return false
}

// MaskSecret masks an API key or sensitive secret string.
func MaskSecret(s string) string {
	if len(s) <= 6 {
		return "••••"
	}
	return s[:3] + "..." + s[len(s)-3:]
}

// IsMasked checks if a string is a masked placeholder.
func IsMasked(s string) bool {
	return s == "••••" || strings.Contains(s, "...")
}

func isAllowedPrivateHost(hostPort string) bool {
	raw := strings.TrimSpace(os.Getenv("API_ALLOWED_PRIVATE_HOSTS"))
	if raw == "" {
		return false
	}
	for _, entry := range strings.Split(raw, ",") {
		e := strings.ToLower(strings.TrimSpace(entry))
		if e != "" && e == strings.ToLower(strings.TrimSpace(hostPort)) {
			return true
		}
	}
	return false
}

// AssertSafeURL verifies that a target URL is not a loopback, link-local, or private IP address.
func AssertSafeURL(rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}

	allowLocal := testing.Testing() || strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_ALLOW_LOCAL_LLM")), "true")
	allowPrivate := isAllowedPrivateHost(u.Host) || isAllowedPrivateHost(u.Hostname())

	if u.Scheme != "https" {
		if u.Scheme == "http" && (allowLocal || allowPrivate) {
			// Permitted only for test harness stubs or explicitly allowlisted internal hosts
		} else {
			return fmt.Errorf("unsupported scheme %q: https is required", u.Scheme)
		}
	}

	host := u.Hostname()
	if host == "" {
		return errors.New("endpoint URL missing valid hostname")
	}
	if allowPrivate {
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return errors.New("localhost URLs are rejected for enterprise safety")
	}

	if allowLocal && strings.HasSuffix(strings.ToLower(host), ".invalid") {
		return nil
	}

	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("failed resolving endpoint hostname %q: %w", host, err)
	}

	for _, ip := range ips {
		if isRestrictedIP(ip) {
			return fmt.Errorf("URL resolves to protected network address %s", ip.String())
		}
	}

	return nil
}

// NewSafeHTTPClient returns an http.Client configured with socket-level IP pinning to block DNS rebinding.
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				host = address
			}
			ip := net.ParseIP(host)
			if ip != nil && isRestrictedIP(ip) {
				return fmt.Errorf("connection to restricted IP %s blocked by SSRF defense", ip.String())
			}
			return nil
		},
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if isRestrictedIP(ip) {
					return nil, fmt.Errorf("SSRF protection: IP %s is restricted", ip.String())
				}
			}
			if len(ips) == 0 {
				return nil, errors.New("no IP addresses found for host")
			}
			// Try verified IPv4 addresses before IPv6 so IPv4-only VPCs/containers
			// don't fail on an unreachable ips[0] AAAA record, while still dialing
			// only pre-verified IPs under dialer.Control SSRF pinning.
			ordered := make([]net.IP, 0, len(ips))
			for _, ip := range ips {
				if ip.To4() != nil {
					ordered = append(ordered, ip)
				}
			}
			for _, ip := range ips {
				if ip.To4() == nil {
					ordered = append(ordered, ip)
				}
			}
			var lastErr error
			for _, ip := range ordered {
				pinnedAddr := net.JoinHostPort(ip.String(), port)
				conn, dialErr := dialer.DialContext(ctx, network, pinnedAddr)
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
				if ctx.Err() != nil {
					break
				}
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        50,
		IdleConnTimeout:     60 * time.Second,
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: netguard.RedirectPolicy(netguard.Options{
			AllowHTTPLoopback:    testing.Testing(),
			BlockPrivateNetworks: !testing.Testing(),
		}, 3),
	}
}

func resolveEncryptionKey() ([]byte, error) {
	var keyStr string
	for _, envName := range []string{
		"SCANDRIX_ENCRYPTION_KEY",
		"APP_ENCRYPTION_KEY",
		"SCANDRIX_MASTER_ENCRYPTION_KEY",
		"INTEGRATION_ENCRYPTION_KEY",
		"KMS_MASTER_KEY",
	} {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			keyStr = v
			break
		}
	}
	if keyStr == "" {
		return nil, errors.New("SCANDRIX_ENCRYPTION_KEY or APP_ENCRYPTION_KEY must be configured")
	}
	if len(keyStr) == 64 {
		decoded, err := hex.DecodeString(keyStr)
		if err == nil && len(decoded) == 32 {
			return decoded, nil
		}
	}
	if len(keyStr) == 32 {
		return []byte(keyStr), nil
	}
	h := sha256.Sum256([]byte(keyStr))
	return h[:], nil
}

// EncryptSecret encrypts a secret with AES-256-GCM using SCANDRIX_ENCRYPTION_KEY.
func EncryptSecret(plaintext string) (string, error) {
	key, err := resolveEncryptionKey()
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}

	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return hex.EncodeToString(ciphertext), nil
}

// EncryptSecretForWorkspace encrypts a workspace BYOK secret via TenantKMSRouter
// with workspace_id + PurposeBYOKSecret bound into AES-GCM AAD.
func EncryptSecretForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, plaintext string) (string, error) {
	return byok.EncryptKeyForWorkspace(ctx, router, wsID, plaintext)
}

// DecryptSecretForWorkspace decrypts a stored workspace BYOK secret.
// Tenant KMS envelopes fail closed on CMK revocation/corruption/workspace mismatch;
// legacy ciphertexts are supported via the read-only legacy adapter.
func DecryptSecretForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, rawCiphertext string) (string, error) {
	trimmed := strings.TrimSpace(rawCiphertext)
	if trimmed == "" {
		return "", nil
	}
	if kms.IsTenantKMSEnvelope(trimmed) {
		return byok.DecryptKeyForWorkspace(ctx, router, wsID, trimmed)
	}
	if dec, err := byok.DecryptKey(trimmed); err == nil {
		return dec, nil
	}
	return DecryptSecret(trimmed)
}

// DecryptSecret decrypts base64 AES-256-GCM / KMS envelope ciphertexts (via byok.DecryptKey)
// as well as legacy hex-encoded AES-256-GCM ciphertexts.
func DecryptSecret(rawCiphertext string) (string, error) {
	trimmed := strings.TrimSpace(rawCiphertext)
	if trimmed == "" {
		return "", nil
	}
	if kms.IsTenantKMSEnvelope(trimmed) {
		return "", errors.New("tenant_kms_v1 secret requires workspace ID and TenantKMSRouter")
	}
	if dec, err := byok.DecryptKey(trimmed); err == nil {
		return dec, nil
	}

	key, err := resolveEncryptionKey()
	if err != nil {
		return "", err
	}

	data, err := hex.DecodeString(rawCiphertext)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonceSize := gcm.NonceSize()
	if len(data) < nonceSize {
		return "", errors.New("malformed ciphertext")
	}

	nonce, ciphertext := data[:nonceSize], data[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", err
	}

	return string(plaintext), nil
}
