package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// MDMPolicy defines enterprise-managed defaults loaded from /etc/scandrix/policy.json.
type MDMPolicy struct {
	EnforcedAPIURL    string `json:"enforced_api_url,omitempty"`
	EnforcedWebURL    string `json:"enforced_web_url,omitempty"`
	RequireTLS        bool   `json:"require_tls,omitempty"`
	DisableDeviceFlow bool   `json:"disable_device_flow,omitempty"`
}

// StoredCredentials holds OAuth tokens encrypted or stored safely under 0600 permissions.
type StoredCredentials struct {
	APIURL       string `json:"api_url"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at"`
}

// LoadMDMPolicy reads optional IT/MDM configuration from /etc/scandrix/policy.json.
func LoadMDMPolicy(path string) MDMPolicy {
	if path == "" {
		path = "/etc/scandrix/policy.json"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return MDMPolicy{}
	}
	var p MDMPolicy
	_ = json.Unmarshal(raw, &p)
	return p
}

func defaultCredPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".scandrix-credentials.json"
	}
	return filepath.Join(home, ".scandrix", "credentials.json")
}

func saveCredentialsWithFlock(path string, creds StoredCredentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := lockFileExclusive(f); err != nil {
		return err
	}
	defer unlockFile(f)
	raw, _ := json.MarshalIndent(creds, "", "  ")
	_, err = f.Write(raw)
	return err
}

func loadCredentials(path string) (StoredCredentials, error) {
	if path == "" {
		path = defaultCredPath()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return StoredCredentials{}, err
	}
	var creds StoredCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return StoredCredentials{}, err
	}
	return creds, nil
}

func validateSkillSlug(slug string) bool {
	if len(slug) < 2 || len(slug) > 64 {
		return false
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLower && !isDigit {
			return false
		}
		if !isLower && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// resolveAPIURLAndToken enforces MDM policy, resolves persisted ~/.scandrix/credentials.json tokens,
// and refreshes expired access tokens atomically under flock using RefreshToken.
func resolveAPIURLAndToken(flagAPIURL, flagToken, caCertPath string) (apiURL, token string, client *http.Client, err error) {
	return resolveAPIURLAndTokenAt(defaultCredPath(), LoadMDMPolicy(""), flagAPIURL, flagToken, caCertPath)
}

func resolveAPIURLAndTokenAt(credPath string, mdm MDMPolicy, flagAPIURL, flagToken, caCertPath string) (apiURL, token string, client *http.Client, err error) {
	creds, credErr := loadCredentials(credPath)
	apiURL = strings.TrimSpace(flagAPIURL)
	if mdm.EnforcedAPIURL != "" {
		apiURL = mdm.EnforcedAPIURL
	}
	if apiURL == "" && credErr == nil && creds.APIURL != "" {
		apiURL = creds.APIURL
	}
	if apiURL == "" {
		apiURL = "https://api.scandrix.dev"
	}
	validated, vErr := validateAPIBaseURL(apiURL)
	if vErr != nil {
		return "", "", nil, vErr
	}
	if mdm.RequireTLS {
		if u, pErr := url.Parse(validated); pErr != nil || u.Scheme != "https" {
			return "", "", nil, fmt.Errorf("MDM policy require_tls rejects non-HTTPS endpoint %q", validated)
		}
	}
	apiURL = validated

	client, err = newHardenedHTTPClient(caCertPath, 30*time.Second)
	if err != nil {
		return "", "", nil, err
	}

	token = strings.TrimSpace(flagToken)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("SCANDRIX_TOKEN"))
	}
	if token == "" && credErr == nil {
		if creds.ExpiresAt > 0 && time.Now().UTC().Unix() >= creds.ExpiresAt-30 && strings.TrimSpace(creds.RefreshToken) != "" {
			if refreshed, refErr := refreshCLICredentials(credPath, client, apiURL, creds); refErr == nil && refreshed.AccessToken != "" {
				creds = refreshed
			}
		}
		token = strings.TrimSpace(creds.AccessToken)
	}
	return apiURL, token, client, nil
}

func refreshCLICredentials(credPath string, client *http.Client, apiURL string, current StoredCredentials) (StoredCredentials, error) {
	body, _ := json.Marshal(map[string]string{"refresh_token": current.RefreshToken})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, apiURL+"/v1/auth/ide/refresh", bytes.NewReader(body))
	if err != nil {
		return StoredCredentials{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return StoredCredentials{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return StoredCredentials{}, fmt.Errorf("token refresh HTTP %d", resp.StatusCode)
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tokResp); err != nil || tokResp.AccessToken == "" {
		return StoredCredentials{}, fmt.Errorf("invalid refresh payload")
	}
	next := StoredCredentials{
		APIURL:       apiURL,
		AccessToken:  tokResp.AccessToken,
		RefreshToken: tokResp.RefreshToken,
		ExpiresAt:    time.Now().UTC().Unix() + maxInt64(tokResp.ExpiresIn, 900),
	}
	if next.RefreshToken == "" {
		next.RefreshToken = current.RefreshToken
	}
	_ = saveCredentialsWithFlock(credPath, next)
	return next, nil
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func resolveCLIToken(flagToken string) string {
	_, tok, _, err := resolveAPIURLAndToken("", flagToken, "")
	if err != nil {
		return strings.TrimSpace(flagToken)
	}
	return tok
}

// GeneratePKCE creates a cryptographically random verifier and S256 challenge per RFC 7636 / RFC 9700.
func GeneratePKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func runAuthCmd(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: scandrix auth <login|status|logout>")
		return 1
	}
	switch args[0] {
	case "status":
		creds, err := loadCredentials("")
		if err != nil || creds.AccessToken == "" {
			fmt.Println("Not authenticated. Run `scandrix auth login`.")
			return 1
		}
		fmt.Printf("Authenticated against %s (expires unix=%d)\n", creds.APIURL, creds.ExpiresAt)
		return 0
	case "logout":
		_ = os.Remove(defaultCredPath())
		fmt.Println("Removed local ScanDrix CLI credentials.")
		return 0
	case "login":
		return runAuthLoginCmd(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "Unknown auth subcommand %q\n", args[0])
		return 1
	}
}

func runAuthLoginCmd(args []string) int {
	fs := flag.NewFlagSet("auth login", flag.ContinueOnError)
	var apiURL, webURL, caCertPath string
	fs.StringVar(&apiURL, "api-url", strings.TrimSpace(os.Getenv("SCANDRIX_API_URL")), "API base URL")
	fs.StringVar(&webURL, "web-url", strings.TrimSpace(os.Getenv("SCANDRIX_WEB_URL")), "Dashboard URL")
	fs.StringVar(&caCertPath, "ca-cert", "", "Custom CA PEM")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	mdm := LoadMDMPolicy("")
	if mdm.DisableDeviceFlow {
		fmt.Fprintln(os.Stderr, "Error: interactive browser login disabled by MDM policy (disable_device_flow=true); configure SCANDRIX_TOKEN via CI/workload secret.")
		return 1
	}
	if mdm.EnforcedAPIURL != "" {
		apiURL = mdm.EnforcedAPIURL
	}
	if apiURL == "" {
		apiURL = "https://api.scandrix.dev"
	}
	if mdm.EnforcedWebURL != "" {
		webURL = mdm.EnforcedWebURL
	}
	if webURL == "" {
		webURL = "https://app.scandrix.dev"
	}
	validatedAPI, err := validateAPIBaseURL(apiURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid API URL: %v\n", err)
		return 1
	}
	if mdm.RequireTLS {
		if u, pErr := url.Parse(validatedAPI); pErr != nil || u.Scheme != "https" {
			fmt.Fprintln(os.Stderr, "Error: MDM policy require_tls rejects non-HTTPS API URL.")
			return 1
		}
	}
	apiURL = validatedAPI

	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		fmt.Fprintf(os.Stderr, "PKCE generation failed: %v\n", err)
		return 1
	}
	stateRaw := make([]byte, 16)
	_, _ = rand.Read(stateRaw)
	state := hex.EncodeToString(stateRaw)

	// Bind RFC 9700 strictly to IPv4 loopback ephemeral port 127.0.0.1:0.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed binding 127.0.0.1 loopback listener: %v\n", err)
		return 1
	}
	defer ln.Close()
	callbackURL := fmt.Sprintf("http://%s/callback", ln.Addr().String())

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/callback" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Get("state") != state {
				http.Error(w, "invalid OAuth state", http.StatusBadRequest)
				return
			}
			code := strings.TrimSpace(r.URL.Query().Get("code"))
			if code == "" {
				http.Error(w, "missing code", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte("ScanDrix CLI authentication complete. You may close this browser window."))
			select {
			case codeCh <- code:
			default:
			}
		}),
	}
	go func() {
		if sErr := srv.Serve(ln); sErr != nil && sErr != http.ErrServerClosed {
			errCh <- sErr
		}
	}()
	defer srv.Close()

	authURL := fmt.Sprintf("%s/auth/ide?redirect_uri=%s&code_challenge=%s&code_challenge_method=S256&state=%s",
		strings.TrimRight(webURL, "/"), url.QueryEscape(callbackURL), url.QueryEscape(challenge), url.QueryEscape(state))
	fmt.Printf("Open this URL in your browser to authenticate:\n  %s\n\nWaiting on %s ...\n", authURL, callbackURL)
	_ = openURLInBrowser(authURL)

	var authCode string
	select {
	case authCode = <-codeCh:
	case sErr := <-errCh:
		fmt.Fprintf(os.Stderr, "Loopback callback error: %v\n", sErr)
		return 1
	case <-time.After(3 * time.Minute):
		fmt.Fprintln(os.Stderr, "Timed out waiting for PKCE loopback callback.")
		return 1
	}

	httpClient, err := newHardenedHTTPClient(caCertPath, 20*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "HTTP client error: %v\n", err)
		return 1
	}
	exBody, _ := json.Marshal(map[string]string{
		"code":          authCode,
		"code_verifier": verifier,
		"redirect_uri":  callbackURL,
	})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, apiURL+"/v1/auth/ide/exchange", bytes.NewReader(exBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "PKCE exchange failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "Exchange failed (HTTP %d): %s\n", resp.StatusCode, string(raw))
		return 1
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil || tokResp.AccessToken == "" {
		fmt.Fprintf(os.Stderr, "Invalid exchange response: %v\n", err)
		return 1
	}
	if err := saveCredentialsWithFlock(defaultCredPath(), StoredCredentials{
		APIURL:       apiURL,
		AccessToken:  tokResp.AccessToken,
		RefreshToken: tokResp.RefreshToken,
		ExpiresAt:    time.Now().UTC().Unix() + tokResp.ExpiresIn,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Failed saving credentials: %v\n", err)
		return 1
	}
	fmt.Println("ScanDrix CLI authenticated and credentials saved cleanly (0600).")
	return 0
}

func runAPICmd(args []string) int {
	fs := flag.NewFlagSet("api", flag.ContinueOnError)
	var apiURL, token, caCertPath, dataJSON, idemKey string
	fs.StringVar(&apiURL, "api-url", strings.TrimSpace(os.Getenv("SCANDRIX_API_URL")), "API base URL")
	fs.StringVar(&token, "token", "", "Bearer JWT")
	fs.StringVar(&caCertPath, "ca-cert", "", "Custom CA PEM")
	fs.StringVar(&dataJSON, "data", "", "JSON payload")
	fs.StringVar(&idemKey, "idempotency-key", "", "Idempotency-Key header for POST/PUT/PATCH")
	if err := fs.Parse(args); err != nil || fs.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "Usage: scandrix api [flags] <METHOD> <PATH>")
		return 1
	}
	method := strings.ToUpper(fs.Arg(0))
	path := "/" + strings.TrimLeft(fs.Arg(1), "/")

	validated, tok, client, err := resolveAPIURLAndToken(apiURL, token, caCertPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Configuration error: %v\n", err)
		return 1
	}
	if tok == "" {
		fmt.Fprintln(os.Stderr, "Error: authenticated token required (`scandrix auth login` or --token).")
		return 1
	}
	var bodyReader io.Reader
	if dataJSON != "" {
		bodyReader = strings.NewReader(dataJSON)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, validated+path, bodyReader)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Request error: %v\n", err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if dataJSON != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "API request failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	fmt.Println(string(raw))
	if resp.StatusCode >= 400 {
		return 1
	}
	return 0
}

func runSkillsCmd(args []string) int {
	if len(args) < 2 || args[0] != "install" {
		fmt.Fprintln(os.Stderr, "Usage: scandrix skills install <slug> [--api-url URL --token JWT]")
		return 1
	}
	slug := strings.ToLower(strings.TrimSpace(args[1]))
	if !validateSkillSlug(slug) {
		fmt.Fprintf(os.Stderr, "Invalid skill slug %q: must match ^[a-z0-9][a-z0-9_-]{1,63}$.\n", slug)
		return 1
	}
	fs := flag.NewFlagSet("skills install", flag.ContinueOnError)
	var apiURL, token, caCertPath, outDir string
	fs.StringVar(&apiURL, "api-url", strings.TrimSpace(os.Getenv("SCANDRIX_API_URL")), "API base URL")
	fs.StringVar(&token, "token", "", "Bearer JWT")
	fs.StringVar(&caCertPath, "ca-cert", "", "Custom CA PEM")
	fs.StringVar(&outDir, "dir", ".scandrix/skills", "Target skills directory")
	if err := fs.Parse(args[2:]); err != nil {
		return 1
	}
	validated, tok, client, err := resolveAPIURLAndToken(apiURL, token, caCertPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Configuration error: %v\n", err)
		return 1
	}
	if tok == "" {
		fmt.Fprintln(os.Stderr, "Error: SCANDRIX_TOKEN or `scandrix auth login` required.")
		return 1
	}
	// #nosec G704 -- validated by resolveAPIURLAndToken (HTTPS required except loopback, no userinfo)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s/api/v1/chatops/skills/%s/download", validated, url.PathEscape(slug)), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := client.Do(req) // #nosec G704 -- validated API URL and strict redirect policy in resolveAPIURLAndToken
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed downloading skill %q: %v\n", slug, err)
		return 1
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "Skill fetch failed (HTTP %d): %s\n", resp.StatusCode, string(raw))
		return 1
	}
	var sk struct {
		Slug          string `json:"slug"`
		SkillMarkdown string `json:"skill_markdown"`
		SHA256Digest  string `json:"sha256_digest"`
	}
	if err := json.Unmarshal(raw, &sk); err != nil {
		fmt.Fprintf(os.Stderr, "Malformed skill JSON: %v\n", err)
		return 1
	}
	sum := sha256.Sum256([]byte(sk.SkillMarkdown))
	actual := hex.EncodeToString(sum[:])
	if !strings.EqualFold(actual, strings.TrimSpace(sk.SHA256Digest)) {
		fmt.Fprintf(os.Stderr, "SHA-256 verification failed for %s: expected %s got %s\n", slug, sk.SHA256Digest, actual)
		return 2
	}
	cleanSlug := filepath.Base(sk.Slug)
	destDir := filepath.Join(outDir, cleanSlug)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "Mkdir failed: %v\n", err)
		return 1
	}
	destFile := filepath.Join(destDir, "SKILL.md")
	if err := os.WriteFile(destFile, []byte(sk.SkillMarkdown), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "Write failed: %v\n", err)
		return 1
	}
	fmt.Printf("Installed verified skill %q (sha256:%s) -> %s\n", cleanSlug, actual[:12], destFile)
	return 0
}

func openURLInBrowser(targetURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	return cmd.Start()
}
