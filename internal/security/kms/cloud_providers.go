package kms

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/netguard"
)

// CloudKMSConfig configures an external cloud/HSM MasterKeyProvider backend.
// All credentials are supplied via runtime configuration/secret manager, never hardcoded.
type CloudKMSConfig struct {
	Provider    string // "aws_kms", "gcp_kms", "azure_kv", "vault_transit"
	KeyURI      string
	Region      string
	Endpoint    string
	AccessKey    string
	SecretKey    string
	SessionToken string // optional temporary STS security token (X-Amz-Security-Token)
	BearerToken  string
	TokenSource  func(context.Context) (string, error) // optional refreshing bearer token source
	HTTPClient   *http.Client                          // optional test injection; nil constructs SSRF-hardened netguard client
}

func newCloudKMSHTTPClient(allowedHosts []string, hostSuffix string, override *http.Client) *http.Client {
	if override != nil {
		return override
	}
	return netguard.NewClient(15, netguard.Options{
		AllowedHosts:         allowedHosts,
		AllowHostSuffix:      hostSuffix,
		BlockPrivateNetworks: true,
		DisableRedirects:     true,
	})
}

// AWSKMSProvider implements MasterKeyProvider using AWS KMS SigV4 REST endpoints.
type AWSKMSProvider struct {
	endpoint     string
	region       string
	accessKey    string
	secretKey    string
	sessionToken string
	httpClient   *http.Client
	now          func() time.Time
}

// NewAWSKMSProvider creates an SSRF-safe AWS KMS backend.
func NewAWSKMSProvider(cfg CloudKMSConfig) (*AWSKMSProvider, error) {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://kms.%s.amazonaws.com", region)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid AWS KMS endpoint %q", endpoint)
	}
	return &AWSKMSProvider{
		endpoint:     strings.TrimRight(endpoint, "/"),
		region:       region,
		accessKey:    strings.TrimSpace(cfg.AccessKey),
		secretKey:    strings.TrimSpace(cfg.SecretKey),
		sessionToken: strings.TrimSpace(cfg.SessionToken),
		httpClient:   newCloudKMSHTTPClient([]string{u.Hostname()}, "", cfg.HTTPClient),
		now:          func() time.Time { return time.Now().UTC() },
	}, nil
}

func (p *AWSKMSProvider) Encrypt(ctx context.Context, keyID string, plaintext []byte) ([]byte, int, error) {
	if p.accessKey == "" || p.secretKey == "" {
		return nil, 0, errors.New("aws_kms credentials unavailable")
	}
	payload, _ := json.Marshal(map[string]any{
		"KeyId":     keyID,
		"Plaintext": base64.StdEncoding.EncodeToString(plaintext),
	})
	raw, err := p.doSigned(ctx, "TrentService.Encrypt", payload)
	if err != nil {
		return nil, 0, err
	}
	var resp struct {
		CiphertextBlob string `json:"CiphertextBlob"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, 0, err
	}
	blob, err := base64.StdEncoding.DecodeString(resp.CiphertextBlob)
	if err != nil {
		return nil, 0, err
	}
	return blob, 1, nil
}

func (p *AWSKMSProvider) Decrypt(ctx context.Context, _ string, _ int, ciphertext []byte) ([]byte, error) {
	if p.accessKey == "" || p.secretKey == "" {
		return nil, errors.New("aws_kms credentials unavailable")
	}
	payload, _ := json.Marshal(map[string]any{
		"CiphertextBlob": base64.StdEncoding.EncodeToString(ciphertext),
	})
	raw, err := p.doSigned(ctx, "TrentService.Decrypt", payload)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Plaintext string `json:"Plaintext"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(resp.Plaintext)
}

func (p *AWSKMSProvider) Rotate(ctx context.Context, keyID string) (int, error) {
	if p.accessKey == "" || p.secretKey == "" {
		return 0, errors.New("aws_kms credentials unavailable")
	}
	if strings.TrimSpace(keyID) == "" {
		return 0, errors.New("aws_kms keyID is required for rotation")
	}
	payload, _ := json.Marshal(map[string]any{
		"KeyId": keyID,
	})
	if _, err := p.doSigned(ctx, "TrentService.RotateKeyOnDemand", payload); err != nil {
		return 0, err
	}
	return p.GetActiveVersion(ctx, keyID)
}

func (p *AWSKMSProvider) GetActiveVersion(ctx context.Context, keyID string) (int, error) {
	if p.accessKey == "" || p.secretKey == "" {
		return 0, errors.New("aws_kms credentials unavailable")
	}
	if strings.TrimSpace(keyID) == "" {
		return 0, errors.New("aws_kms keyID is required")
	}
	payload, _ := json.Marshal(map[string]any{
		"KeyId": keyID,
	})
	raw, err := p.doSigned(ctx, "TrentService.ListKeyRotations", payload)
	if err != nil {
		return 0, err
	}
	var resp struct {
		Rotations []json.RawMessage `json:"Rotations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	if len(resp.Rotations) > 0 {
		return len(resp.Rotations), nil
	}
	return 1, nil
}

func (p *AWSKMSProvider) doSigned(ctx context.Context, target string, payload []byte) ([]byte, error) {
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	now := p.now()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := sha256Hex(payload)

	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", target)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("Host", u.Host)

	var canonicalHeaders, signedHeaders string
	if p.sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", p.sessionToken)
		canonicalHeaders = fmt.Sprintf(
			"content-type:application/x-amz-json-1.1\nhost:%s\nx-amz-date:%s\nx-amz-security-token:%s\nx-amz-target:%s\n",
			u.Host, amzDate, p.sessionToken, target,
		)
		signedHeaders = "content-type;host;x-amz-date;x-amz-security-token;x-amz-target"
	} else {
		canonicalHeaders = fmt.Sprintf(
			"content-type:application/x-amz-json-1.1\nhost:%s\nx-amz-date:%s\nx-amz-target:%s\n",
			u.Host, amzDate, target,
		)
		signedHeaders = "content-type;host;x-amz-date;x-amz-target"
	}
	canonicalReq := "POST\n/\n\n" + canonicalHeaders + "\n" + signedHeaders + "\n" + payloadHash
	scope := fmt.Sprintf("%s/%s/kms/aws4_request", dateStamp, p.region)
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonicalReq))

	sigKey := deriveAWS4SigningKey(p.secretKey, dateStamp, p.region, "kms")
	sig := hex.EncodeToString(hmacSHA256(sigKey, []byte(stringToSign)))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		p.accessKey, scope, signedHeaders, sig))

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("aws_kms %s HTTP %d", target, resp.StatusCode)
	}
	return body, nil
}

// GCPKMSProvider implements MasterKeyProvider via Cloud KMS REST v1.
type GCPKMSProvider struct {
	baseURL     string
	token       string
	tokenSource func(context.Context) (string, error)
	httpClient  *http.Client
}

func NewGCPKMSProvider(cfg CloudKMSConfig) (*GCPKMSProvider, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = "https://cloudkms.googleapis.com"
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid GCP KMS endpoint %q", endpoint)
	}
	return &GCPKMSProvider{
		baseURL:     strings.TrimRight(endpoint, "/"),
		token:       strings.TrimSpace(cfg.BearerToken),
		tokenSource: cfg.TokenSource,
		httpClient:  newCloudKMSHTTPClient([]string{u.Hostname()}, "", cfg.HTTPClient),
	}, nil
}

func (g *GCPKMSProvider) resolveToken(ctx context.Context) (string, error) {
	if g.tokenSource != nil {
		tok, err := g.tokenSource(ctx)
		if err != nil {
			return "", fmt.Errorf("gcp_kms token refresh failed: %w", err)
		}
		if strings.TrimSpace(tok) != "" {
			return strings.TrimSpace(tok), nil
		}
	}
	if g.token == "" {
		return "", errors.New("gcp_kms bearer token unavailable")
	}
	return g.token, nil
}

func (g *GCPKMSProvider) Encrypt(ctx context.Context, keyID string, plaintext []byte) ([]byte, int, error) {
	tok, err := g.resolveToken(ctx)
	if err != nil {
		return nil, 0, err
	}
	raw, err := doBearerJSON(ctx, g.httpClient, tok, http.MethodPost,
		fmt.Sprintf("%s/v1/%s:encrypt", g.baseURL, strings.TrimLeft(keyID, "/")),
		map[string]string{"plaintext": base64.StdEncoding.EncodeToString(plaintext)})
	if err != nil {
		return nil, 0, err
	}
	var resp struct {
		Ciphertext      string `json:"ciphertext"`
		CryptoKeyVersion string `json:"name"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, 0, err
	}
	ct, err := base64.StdEncoding.DecodeString(resp.Ciphertext)
	if err != nil {
		return nil, 0, err
	}
	ver := parseVersionSuffix(resp.CryptoKeyVersion)
	if ver <= 0 {
		ver = 1
	}
	return ct, ver, nil
}

func (g *GCPKMSProvider) Decrypt(ctx context.Context, keyID string, _ int, ciphertext []byte) ([]byte, error) {
	tok, err := g.resolveToken(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := doBearerJSON(ctx, g.httpClient, tok, http.MethodPost,
		fmt.Sprintf("%s/v1/%s:decrypt", g.baseURL, strings.TrimLeft(keyID, "/")),
		map[string]string{"ciphertext": base64.StdEncoding.EncodeToString(ciphertext)})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Plaintext string `json:"plaintext"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(resp.Plaintext)
}

func (g *GCPKMSProvider) Rotate(ctx context.Context, keyID string) (int, error) {
	tok, err := g.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	cleanKey := strings.TrimLeft(strings.TrimSpace(keyID), "/")
	if cleanKey == "" {
		return 0, errors.New("gcp_kms keyID is required for rotation")
	}
	createdRaw, err := doBearerJSON(ctx, g.httpClient, tok, http.MethodPost,
		fmt.Sprintf("%s/v1/%s/cryptoKeyVersions", g.baseURL, cleanKey),
		map[string]any{})
	if err != nil {
		return 0, err
	}
	var created struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil {
		return 0, err
	}
	if created.Name == "" {
		return 0, errors.New("gcp_kms rotate did not return new cryptoKeyVersion name")
	}
	versionID := created.Name
	if idx := strings.LastIndex(created.Name, "/"); idx >= 0 && idx+1 < len(created.Name) {
		versionID = created.Name[idx+1:]
	}
	_, err = doBearerJSON(ctx, g.httpClient, tok, http.MethodPost,
		fmt.Sprintf("%s/v1/%s:updatePrimaryVersion", g.baseURL, cleanKey),
		map[string]string{"cryptoKeyVersionId": versionID})
	if err != nil {
		return 0, err
	}
	if ver := parseVersionSuffix(created.Name); ver > 0 {
		return ver, nil
	}
	return g.GetActiveVersion(ctx, keyID)
}

func (g *GCPKMSProvider) GetActiveVersion(ctx context.Context, keyID string) (int, error) {
	tok, err := g.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	cleanKey := strings.TrimLeft(strings.TrimSpace(keyID), "/")
	if cleanKey == "" {
		return 0, errors.New("gcp_kms keyID is required")
	}
	raw, err := doBearerJSON(ctx, g.httpClient, tok, http.MethodGet,
		fmt.Sprintf("%s/v1/%s", g.baseURL, cleanKey), nil)
	if err != nil {
		return 0, err
	}
	var keyMeta struct {
		Primary struct {
			Name string `json:"name"`
		} `json:"primary"`
	}
	if err := json.Unmarshal(raw, &keyMeta); err != nil {
		return 0, err
	}
	if ver := parseVersionSuffix(keyMeta.Primary.Name); ver > 0 {
		return ver, nil
	}
	return 0, errors.New("gcp_kms primary version missing from response")
}

// AzureKeyVaultProvider implements MasterKeyProvider using Azure Key Vault wrap/unwrap REST APIs.
type AzureKeyVaultProvider struct {
	vaultURL    string
	token       string
	tokenSource func(context.Context) (string, error)
	httpClient  *http.Client
}

func NewAzureKeyVaultProvider(cfg CloudKMSConfig) (*AzureKeyVaultProvider, error) {
	vaultURL := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	u, err := url.Parse(vaultURL)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid Azure Key Vault URL %q", vaultURL)
	}
	return &AzureKeyVaultProvider{
		vaultURL:    vaultURL,
		token:       strings.TrimSpace(cfg.BearerToken),
		tokenSource: cfg.TokenSource,
		httpClient:  newCloudKMSHTTPClient([]string{u.Hostname()}, "vault.azure.net", cfg.HTTPClient),
	}, nil
}

func (a *AzureKeyVaultProvider) resolveToken(ctx context.Context) (string, error) {
	if a.tokenSource != nil {
		tok, err := a.tokenSource(ctx)
		if err != nil {
			return "", fmt.Errorf("azure_kv token refresh failed: %w", err)
		}
		if strings.TrimSpace(tok) != "" {
			return strings.TrimSpace(tok), nil
		}
	}
	if a.token == "" {
		return "", errors.New("azure_kv bearer token unavailable")
	}
	return a.token, nil
}

func (a *AzureKeyVaultProvider) Encrypt(ctx context.Context, keyID string, plaintext []byte) ([]byte, int, error) {
	tok, err := a.resolveToken(ctx)
	if err != nil {
		return nil, 0, err
	}
	raw, err := doBearerJSON(ctx, a.httpClient, tok, http.MethodPost,
		fmt.Sprintf("%s/keys/%s/wrapkey?api-version=7.4", a.vaultURL, strings.TrimLeft(keyID, "/")),
		map[string]string{"alg": "RSA-OAEP-256", "value": base64.RawURLEncoding.EncodeToString(plaintext)})
	if err != nil {
		return nil, 0, err
	}
	var resp struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, 0, err
	}
	ct, err := base64.RawURLEncoding.DecodeString(resp.Value)
	return ct, 1, err
}

func (a *AzureKeyVaultProvider) Decrypt(ctx context.Context, keyID string, _ int, ciphertext []byte) ([]byte, error) {
	tok, err := a.resolveToken(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := doBearerJSON(ctx, a.httpClient, tok, http.MethodPost,
		fmt.Sprintf("%s/keys/%s/unwrapkey?api-version=7.4", a.vaultURL, strings.TrimLeft(keyID, "/")),
		map[string]string{"alg": "RSA-OAEP-256", "value": base64.RawURLEncoding.EncodeToString(ciphertext)})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return base64.RawURLEncoding.DecodeString(resp.Value)
}

func (a *AzureKeyVaultProvider) Rotate(ctx context.Context, keyID string) (int, error) {
	tok, err := a.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	cleanKey := strings.TrimLeft(strings.TrimSpace(keyID), "/")
	if cleanKey == "" {
		return 0, errors.New("azure_kv keyID is required for rotation")
	}
	_, err = doBearerJSON(ctx, a.httpClient, tok, http.MethodPost,
		fmt.Sprintf("%s/keys/%s/rotate?api-version=7.4", a.vaultURL, cleanKey),
		map[string]any{})
	if err != nil {
		return 0, err
	}
	return a.GetActiveVersion(ctx, keyID)
}

func (a *AzureKeyVaultProvider) GetActiveVersion(ctx context.Context, keyID string) (int, error) {
	tok, err := a.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	cleanKey := strings.TrimLeft(strings.TrimSpace(keyID), "/")
	if cleanKey == "" {
		return 0, errors.New("azure_kv keyID is required")
	}
	rawKey, err := doBearerJSON(ctx, a.httpClient, tok, http.MethodGet,
		fmt.Sprintf("%s/keys/%s?api-version=7.4", a.vaultURL, cleanKey), nil)
	if err != nil {
		return 0, err
	}
	var activeResp struct {
		Key struct {
			Kid string `json:"kid"`
		} `json:"key"`
	}
	if err := json.Unmarshal(rawKey, &activeResp); err != nil {
		return 0, err
	}
	rawVers, err := doBearerJSON(ctx, a.httpClient, tok, http.MethodGet,
		fmt.Sprintf("%s/keys/%s/versions?api-version=7.4", a.vaultURL, cleanKey), nil)
	if err != nil {
		return 0, err
	}
	var versResp struct {
		Value []struct {
			Kid string `json:"kid"`
		} `json:"value"`
	}
	if err := json.Unmarshal(rawVers, &versResp); err != nil {
		return 0, err
	}
	if activeResp.Key.Kid != "" {
		for i, v := range versResp.Value {
			if v.Kid == activeResp.Key.Kid {
				return i + 1, nil
			}
		}
	}
	if len(versResp.Value) > 0 {
		return len(versResp.Value), nil
	}
	return 1, nil
}

// VaultTransitProvider implements MasterKeyProvider against HashiCorp Vault Transit Engine.
type VaultTransitProvider struct {
	addr       string
	token      string
	httpClient *http.Client
}

func NewVaultTransitProvider(cfg CloudKMSConfig) (*VaultTransitProvider, error) {
	addr := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	u, err := url.Parse(addr)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid Vault address %q", addr)
	}
	return &VaultTransitProvider{
		addr:       addr,
		token:      strings.TrimSpace(cfg.BearerToken),
		httpClient: newCloudKMSHTTPClient([]string{u.Hostname()}, "", cfg.HTTPClient),
	}, nil
}

func (v *VaultTransitProvider) Encrypt(ctx context.Context, keyID string, plaintext []byte) ([]byte, int, error) {
	if v.token == "" {
		return nil, 0, errors.New("vault_transit token unavailable")
	}
	raw, err := v.doVault(ctx, http.MethodPost, "/v1/transit/encrypt/"+strings.TrimLeft(keyID, "/"), map[string]any{
		"plaintext": base64.StdEncoding.EncodeToString(plaintext),
	})
	if err != nil {
		return nil, 0, err
	}
	var resp struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
			KeyVersion int    `json:"key_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, 0, err
	}
	ver := resp.Data.KeyVersion
	if ver <= 0 {
		ver = 1
	}
	return []byte(resp.Data.Ciphertext), ver, nil
}

func (v *VaultTransitProvider) Decrypt(ctx context.Context, keyID string, _ int, ciphertext []byte) ([]byte, error) {
	if v.token == "" {
		return nil, errors.New("vault_transit token unavailable")
	}
	raw, err := v.doVault(ctx, http.MethodPost, "/v1/transit/decrypt/"+strings.TrimLeft(keyID, "/"), map[string]any{
		"ciphertext": string(ciphertext),
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(resp.Data.Plaintext)
}

func (v *VaultTransitProvider) Rotate(ctx context.Context, keyID string) (int, error) {
	if v.token == "" {
		return 0, errors.New("vault_transit token unavailable")
	}
	raw, err := v.doVault(ctx, http.MethodPost, fmt.Sprintf("/v1/transit/keys/%s/rotate", strings.TrimLeft(keyID, "/")), nil)
	if err != nil {
		return 0, err
	}
	var resp struct {
		Data struct {
			LatestVersion int `json:"latest_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err == nil && resp.Data.LatestVersion > 0 {
		return resp.Data.LatestVersion, nil
	}
	return v.GetActiveVersion(ctx, keyID)
}

func (v *VaultTransitProvider) GetActiveVersion(ctx context.Context, keyID string) (int, error) {
	if v.token == "" {
		return 0, errors.New("vault_transit token unavailable")
	}
	raw, err := v.doVault(ctx, http.MethodGet, fmt.Sprintf("/v1/transit/keys/%s", strings.TrimLeft(keyID, "/")), nil)
	if err != nil {
		return 0, err
	}
	var resp struct {
		Data struct {
			LatestVersion int `json:"latest_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	if resp.Data.LatestVersion <= 0 {
		return 0, errors.New("vault_transit key metadata missing latest_version")
	}
	return resp.Data.LatestVersion, nil
}

func (v *VaultTransitProvider) doVault(ctx context.Context, method, path string, body any) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, v.addr+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Vault-Token", v.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("vault_transit %s returned HTTP %d", path, resp.StatusCode)
	}
	return out, nil
}

func doBearerJSON(ctx context.Context, client *http.Client, token, method, targetURL string, payload any) ([]byte, error) {
	var rdr io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cloud KMS request returned HTTP %d", resp.StatusCode)
	}
	return out, nil
}

func parseVersionSuffix(resourceName string) int {
	trimmed := strings.TrimSpace(resourceName)
	if trimmed == "" {
		return 0
	}
	idx := strings.LastIndex(trimmed, "/")
	if idx >= 0 && idx+1 < len(trimmed) {
		trimmed = trimmed[idx+1:]
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

func deriveAWS4SigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}
