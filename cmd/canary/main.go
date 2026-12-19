package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/instabox"
	"github.com/scandrix/backend/internal/sandbox/sandscale"
	"github.com/scandrix/backend/internal/sandbox/vercel"
)

// Config defines target endpoints and credentials for a synthetic canary probe.
type Config struct {
	APIURL        string
	DashboardURL  string
	WebhookSecret string
	Timeout       time.Duration
}

// CheckResult captures the outcome and latency of one synthetic canary assertion.
type CheckResult struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMs int64  `json:"durationMs"`
	Detail     string `json:"detail,omitempty"`
}

// Report aggregates all synthetic canary checks.
type Report struct {
	Passed  bool          `json:"passed"`
	Checks  []CheckResult `json:"checks"`
	Latency int64         `json:"totalDurationMs"`
}

func main() {
	apiURL := flag.String("api-url", firstNonEmpty(os.Getenv("CANARY_API_URL"), os.Getenv("SCANDRIX_API_URL"), "http://localhost:8080"), "ScanDrix Go API base URL")
	dashURL := flag.String("dashboard-url", firstNonEmpty(os.Getenv("CANARY_DASHBOARD_URL"), ""), "Optional Next.js dashboard base URL")
	webhookSecret := flag.String("webhook-secret", firstNonEmpty(os.Getenv("CANARY_WEBHOOK_SECRET"), os.Getenv("GITHUB_WEBHOOK_SECRET")), "Optional GitHub webhook HMAC secret")
	probeTemplates := flag.Bool("probe-templates", false, "Run hardened sandbox template probe suite across VM-A & VM-B")
	probeProvider := flag.String("provider", "e2b", "Target provider for -probe-templates: e2b, e2b-fallback, vercel, instabox, sandscale, or all")
	timeout := flag.Duration("timeout", 15*time.Second, "Per-request timeout")
	flag.Parse()

	if *probeTemplates {
		cfgLoaded, loadErr := config.Load()
		if loadErr != nil {
			fmt.Fprintf(os.Stderr, "canary config load failed: %v\n", loadErr)
			os.Exit(1)
		}
		target := strings.ToLower(strings.TrimSpace(*probeProvider))
		if target == "" {
			target = "e2b"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		var results []map[string]string
		var probeErrs []string
		runOne := func(name string, fn func() error) {
			if err := fn(); err != nil {
				probeErrs = append(probeErrs, fmt.Sprintf("%s: %v", name, err))
				results = append(results, map[string]string{"provider": name, "status": "fail", "error": err.Error()})
				return
			}
			results = append(results, map[string]string{"provider": name, "status": "pass"})
		}

		switch target {
		case "e2b", "e2b-fallback", "vercel", "instabox", "sandscale", "all":
		default:
			fmt.Fprintf(os.Stderr, "unsupported -provider %q (want e2b, e2b-fallback, vercel, instabox, sandscale, or all)\n", target)
			os.Exit(1)
		}

		if target == "e2b" || target == "all" {
			prov := e2b.NewE2BProvider(e2b.Config{
				APIKey:           cfgLoaded.E2BAPIKey,
				Domain:           cfgLoaded.E2BDomain,
				Endpoint:         cfgLoaded.E2BEndpoint,
				Environment:      string(cfgLoaded.Environment),
				TemplateID:       cfgLoaded.E2BTemplateID,
				TemplateStaticID: cfgLoaded.E2BTemplateStaticID,
				TemplateTestID:   cfgLoaded.E2BTemplateTestID,
				TemplateGraphID:  cfgLoaded.E2BTemplateGraphID,
			})
			runOne("e2b", func() error {
				return e2b.NewCanaryRunner(prov).RunTemplateProbeSuite(ctx)
			})
		}
		if target == "e2b-fallback" || (target == "all" && strings.TrimSpace(cfgLoaded.E2BFallbackAPIKey) != "") {
			fbEndpoint := strings.TrimSpace(cfgLoaded.E2BFallbackEndpoint)
			if fbEndpoint == "" {
				fbEndpoint = cfgLoaded.E2BEndpoint
			}
			prov := e2b.NewE2BProvider(e2b.Config{
				APIKey:           cfgLoaded.E2BFallbackAPIKey,
				Domain:           cfgLoaded.E2BDomain,
				Endpoint:         fbEndpoint,
				Environment:      string(cfgLoaded.Environment),
				TemplateID:       firstNonEmpty(cfgLoaded.E2BFallbackTemplateID, cfgLoaded.E2BTemplateID),
				TemplateStaticID: firstNonEmpty(cfgLoaded.E2BFallbackTemplateStaticID, cfgLoaded.E2BTemplateStaticID),
				TemplateTestID:   firstNonEmpty(cfgLoaded.E2BFallbackTemplateTestID, cfgLoaded.E2BTemplateTestID),
				TemplateGraphID:  firstNonEmpty(cfgLoaded.E2BFallbackTemplateGraphID, cfgLoaded.E2BTemplateGraphID),
			})
			runOne("e2b-fallback", func() error {
				if contracts.IsProductionLikeEnv() {
					if err := prov.ValidateProductionConfig(); err != nil {
						return err
					}
				}
				return e2b.NewCanaryRunner(prov).RunTemplateProbeSuite(ctx)
			})
		}
		if target == "vercel" || (target == "all" && cfgLoaded.VercelSandboxEnabled && strings.TrimSpace(cfgLoaded.VercelToken) != "") {
			vc := vercel.NewProvider(vercel.Config{
				Token:                  cfgLoaded.VercelToken,
				Enabled:                cfgLoaded.VercelSandboxEnabled,
				AccountSlug:            cfgLoaded.VercelAccountSlug,
				ProjectID:              cfgLoaded.VercelProjectID,
				TeamID:                 cfgLoaded.VercelTeamID,
				Environment:            string(cfgLoaded.Environment),
				SnapshotID:             cfgLoaded.VercelSnapshotID,
				SnapshotStaticID:       cfgLoaded.VercelSnapshotStaticID,
				SnapshotTestID:         cfgLoaded.VercelSnapshotTestID,
				SnapshotGraphID:        cfgLoaded.VercelSnapshotGraphID,
				VCPUs:                  cfgLoaded.VercelSandboxVCPUs,
				RequireHardenedRuntime: true,
			})
			runOne("vercel", func() error {
				if contracts.IsProductionLikeEnv() {
					if err := vc.ValidateProductionConfig(); err != nil {
						return err
					}
				}
				return vc.ProbeTemplates(ctx, true)
			})
		}
		if target == "instabox" || target == "all" {
			ib := instabox.NewProvider(instabox.Config{
				BaseURL:                cfgLoaded.InstaboxAPIURL,
				APIKey:                 cfgLoaded.InstaboxAPIKey,
				Environment:            string(cfgLoaded.Environment),
				TemplateID:             cfgLoaded.InstaboxTemplateID,
				TemplateStaticID:       cfgLoaded.InstaboxTemplateStaticID,
				TemplateTestID:         cfgLoaded.InstaboxTemplateTestID,
				TemplateGraphID:        cfgLoaded.InstaboxTemplateGraphID,
				GuestUser:              cfgLoaded.InstaboxGuestUser,
				VCPUs:                  cfgLoaded.InstaboxVCPUs,
				MemMiB:                 cfgLoaded.InstaboxMemMiB,
				RequireHardenedRuntime: true,
			})
			runOne("instabox", func() error {
				if contracts.IsProductionLikeEnv() {
					if err := ib.ValidateProductionConfig(); err != nil {
						return err
					}
				}
				return ib.ProbeTemplates(ctx, true)
			})
		}
		if target == "sandscale" || target == "all" {
			sc := sandscale.NewProvider(sandscale.Config{
				BaseURL:                cfgLoaded.SandscaleAPIURL,
				APIKey:                 cfgLoaded.SandscaleAPIKey,
				Environment:            string(cfgLoaded.Environment),
				TemplateID:             cfgLoaded.SandscaleTemplateID,
				TemplateStaticID:       cfgLoaded.SandscaleTemplateStaticID,
				TemplateTestID:         cfgLoaded.SandscaleTemplateTestID,
				TemplateGraphID:        cfgLoaded.SandscaleTemplateGraphID,
				CPUCount:               cfgLoaded.SandscaleCPUCount,
				MemMB:                  cfgLoaded.SandscaleMemMB,
				DiskMB:                 cfgLoaded.SandscaleDiskMB,
				EnvironmentID:          cfgLoaded.SandscaleEnvironmentID,
				RequireHardenedRuntime: true,
			})
			runOne("sandscale", func() error {
				if contracts.IsProductionLikeEnv() {
					if err := sc.ValidateProductionConfig(); err != nil {
						return err
					}
				}
				return sc.ProbeTemplates(ctx, true)
			})
		}

		enc := json.NewEncoder(os.Stdout)
		_ = enc.Encode(map[string]any{
			"status":  map[bool]string{true: "pass", false: "fail"}[len(probeErrs) == 0],
			"probe":   "sandbox-templates",
			"results": results,
		})
		if len(probeErrs) > 0 {
			fmt.Fprintf(os.Stderr, "template probe failed: %s\n", strings.Join(probeErrs, "; "))
			os.Exit(1)
		}
		return
	}

	cfg := Config{
		APIURL:        strings.TrimRight(strings.TrimSpace(*apiURL), "/"),
		DashboardURL:  strings.TrimRight(strings.TrimSpace(*dashURL), "/"),
		WebhookSecret: strings.TrimSpace(*webhookSecret),
		Timeout:       *timeout,
	}

	report, err := RunCanary(context.Background(), cfg)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)

	if err != nil {
		fmt.Fprintf(os.Stderr, "canary failed: %v\n", err)
		os.Exit(1)
	}
}

// RunCanary executes all API, JWKS, signed-webhook, and dashboard health checks.
func RunCanary(ctx context.Context, cfg Config) (*Report, error) {
	started := time.Now()
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	client := &http.Client{Timeout: cfg.Timeout}
	report := &Report{Passed: true, Checks: make([]CheckResult, 0, 7)}

	var failures []string
	record := func(name string, fn func() (string, error)) {
		t0 := time.Now()
		detail, err := fn()
		dur := time.Since(t0).Milliseconds()
		if err != nil {
			report.Passed = false
			failures = append(failures, fmt.Sprintf("%s: %v", name, err))
			report.Checks = append(report.Checks, CheckResult{
				Name:       name,
				Status:     "fail",
				DurationMs: dur,
				Detail:     err.Error(),
			})
			return
		}
		report.Checks = append(report.Checks, CheckResult{
			Name:       name,
			Status:     "pass",
			DurationMs: dur,
			Detail:     detail,
		})
	}

	record("api_healthz", func() (string, error) {
		return checkJSONProbe(ctx, client, cfg.APIURL+"/healthz")
	})

	record("api_readyz", func() (string, error) {
		return checkJSONProbe(ctx, client, cfg.APIURL+"/readyz")
	})

	record("api_jwks_eddsa", func() (string, error) {
		return checkJWKS(ctx, client, cfg.APIURL+"/.well-known/jwks.json")
	})

	if cfg.WebhookSecret != "" {
		record("webhook_rejects_bad_signature", func() (string, error) {
			return checkBadWebhookSignature(ctx, client, cfg.APIURL+"/webhooks/github")
		})
		record("webhook_signed_ping", func() (string, error) {
			return checkSignedWebhookPing(ctx, client, cfg.APIURL+"/webhooks/github", cfg.WebhookSecret)
		})
	}

	if cfg.DashboardURL != "" {
		record("dashboard_signin_security_headers", func() (string, error) {
			return checkDashboardSignIn(ctx, client, cfg.DashboardURL+"/sign-in")
		})
		record("dashboard_api_version_csp", func() (string, error) {
			return checkDashboardAPIVersion(ctx, client, cfg.DashboardURL+"/api/version")
		})
	}

	report.Latency = time.Since(started).Milliseconds()
	if !report.Passed {
		return report, fmt.Errorf("%s", strings.Join(failures, "; "))
	}
	return report, nil
}

func checkJSONProbe(ctx context.Context, client *http.Client, targetURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("expected 200, got %d (%s)", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("invalid JSON response: %w", err)
	}
	return fmt.Sprintf("HTTP 200 status=%v", parsed["status"]), nil
}

func checkJWKS(ctx context.Context, client *http.Client, targetURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("expected 200, got %d", resp.StatusCode)
	}

	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			Alg string `json:"alg"`
			Kid string `json:"kid"`
			X   string `json:"x"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &jwks); err != nil {
		return "", fmt.Errorf("invalid JWKS JSON: %w", err)
	}
	if len(jwks.Keys) == 0 {
		return "", fmt.Errorf("JWKS contains zero public keys")
	}
	for _, k := range jwks.Keys {
		if k.Kty == "OKP" && k.Crv == "Ed25519" && k.Alg == "EdDSA" && k.Kid != "" && k.X != "" {
			return fmt.Sprintf("keys=%d active_kid=%s", len(jwks.Keys), k.Kid), nil
		}
	}
	return "", fmt.Errorf("no valid Ed25519 EdDSA key found in JWKS")
}

func checkBadWebhookSignature(ctx context.Context, client *http.Client, targetURL string) (string, error) {
	payload := []byte(`{"zen":"canary fail-closed check","hook_id":1}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-GitHub-Delivery", uuid.NewString())
	req.Header.Set("X-Hub-Signature-256", "sha256=0000000000000000000000000000000000000000000000000000000000000000")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return "", fmt.Errorf("expected 401/403 for forged signature, got %d", resp.StatusCode)
	}
	return fmt.Sprintf("rejected forged signature with HTTP %d", resp.StatusCode), nil
}

func checkSignedWebhookPing(ctx context.Context, client *http.Client, targetURL, secret string) (string, error) {
	payload := []byte(`{"zen":"scandrix synthetic canary ping","hook_id":1,"repository":{"full_name":"scandrix/canary"}}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-GitHub-Delivery", uuid.NewString())
	req.Header.Set("X-Hub-Signature-256", sig)

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("expected 2xx for valid HMAC ping, got %d (%s)", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return fmt.Sprintf("HTTP %d signed webhook ping verified", resp.StatusCode), nil
}

func checkDashboardSignIn(ctx context.Context, client *http.Client, targetURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if nosniff := strings.ToLower(resp.Header.Get("X-Content-Type-Options")); nosniff != "nosniff" {
		return "", fmt.Errorf("expected X-Content-Type-Options: nosniff, got %q", nosniff)
	}
	return "HTTP 200 nosniff verified", nil
}

func checkDashboardAPIVersion(ctx context.Context, client *http.Client, targetURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("expected 200, got %d", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") {
		return "", fmt.Errorf("expected strict API CSP default-src 'none', got %q", csp)
	}
	return "HTTP 200 strict API CSP verified", nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
