package kms

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVaultTransit_ValidationHardening(t *testing.T) {
	t.Run("rejects unsafe endpoints and mismatched approle", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  CloudKMSConfig
		}{
			{"non-https remote", CloudKMSConfig{Endpoint: "http://vault.example.com:8200", BearerToken: "t"}},
			{"endpoint with query", CloudKMSConfig{Endpoint: "https://vault.example.com?x=1", BearerToken: "t"}},
			{"endpoint with userinfo", CloudKMSConfig{Endpoint: "https://user:pass@vault.example.com", BearerToken: "t"}},
			{"invalid mount path traversal", CloudKMSConfig{Endpoint: "https://vault.example.com", BearerToken: "t", MountPath: "transit/../sys"}},
			{"invalid auth mount path", CloudKMSConfig{Endpoint: "https://vault.example.com", BearerToken: "t", AuthMountPath: "auth//approle"}},
			{"invalid namespace crlf", CloudKMSConfig{Endpoint: "https://vault.example.com", BearerToken: "t", Namespace: "acme\r\nX-Evil: 1"}},
			{"invalid default key traversal", CloudKMSConfig{Endpoint: "https://vault.example.com", BearerToken: "t", KeyURI: "../sys/raw"}},
			{"approle missing secret_id", CloudKMSConfig{Endpoint: "https://vault.example.com", AppRoleID: "role-1"}},
			{"approle missing role_id", CloudKMSConfig{Endpoint: "https://vault.example.com", AppRoleSecretID: "sec-1"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := NewVaultTransitProvider(tc.cfg)
				require.Error(t, err)
			})
		}
	})

	t.Run("rejects unsafe key IDs on operations", func(t *testing.T) {
		prov, err := NewVaultTransitProvider(CloudKMSConfig{
			Endpoint:    "https://vault.example.com",
			BearerToken: "tok",
		})
		require.NoError(t, err)

		for _, bad := range []string{"", "../keys/other", "mykey?foo=bar", "mykey#frag", "a/b", "key%2f.."} {
			_, _, encErr := prov.Encrypt(context.Background(), bad, []byte("dek"))
			require.Error(t, encErr, "Encrypt should reject %q", bad)
			_, decErr := prov.Decrypt(context.Background(), bad, 1, []byte("vault:v1:abc"))
			require.Error(t, decErr, "Decrypt should reject %q", bad)
			_, rotErr := prov.Rotate(context.Background(), bad)
			require.Error(t, rotErr, "Rotate should reject %q", bad)
			_, verErr := prov.GetActiveVersion(context.Background(), bad)
			require.Error(t, verErr, "GetActiveVersion should reject %q", bad)
		}
	})
}

func TestVaultTransit_NamespaceMountDerivedContextAndDefaultKey(t *testing.T) {
	var lastNamespace string
	var lastPath string
	var lastEncCtx string
	var lastDecCtx string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastNamespace = r.Header.Get("X-Vault-Namespace")
		lastPath = r.URL.Path
		assert.Equal(t, "ns-token", r.Header.Get("X-Vault-Token"))
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/custom/transit/encrypt/"):
			var body struct {
				Plaintext string `json:"plaintext"`
				Context   string `json:"context"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			lastEncCtx = body.Context
			_, _ = w.Write([]byte(`{"data":{"ciphertext":"vault:v3:` + body.Context + `:` + body.Plaintext + `","key_version":3}}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/custom/transit/decrypt/"):
			var body struct {
				Ciphertext string `json:"ciphertext"`
				Context    string `json:"context"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			lastDecCtx = body.Context
			parts := strings.SplitN(body.Ciphertext, ":", 4)
			if len(parts) != 4 || parts[2] != body.Context {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errors":["context mismatch"]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"plaintext":"` + parts[3] + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/custom/transit/keys/scandrix-prd-key":
			_, _ = w.Write([]byte(`{"data":{"latest_version":3}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	prov, err := NewVaultTransitProvider(CloudKMSConfig{
		Endpoint:       srv.URL,
		KeyURI:         "scandrix-prd-key",
		MountPath:      "/custom/transit/",
		Namespace:      "/acme/prod/",
		BearerToken:    "ns-token",
		DerivedContext: true,
		HTTPClient:     srv.Client(),
	})
	require.NoError(t, err)

	// Plain Encrypt without context fails closed when DerivedContext is enabled.
	_, _, err = prov.Encrypt(context.Background(), PlatformFallbackKeyID, []byte("dek"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-empty encryption context")

	encCtx := map[string]string{
		"workspace_id":  "ws-1",
		"repository_id": "repo-9",
		"purpose":       PurposeRepoReadOnlyClone,
	}
	eng := NewKMSEnvelopeEngine(prov)
	env, err := eng.EncryptWithAADAndContext(context.Background(), PlatformFallbackKeyID, []byte("super-secret"), []byte("aad-1"), encCtx)
	require.NoError(t, err)
	assert.Equal(t, "acme/prod", lastNamespace)
	assert.Equal(t, "/v1/custom/transit/encrypt/scandrix-prd-key", lastPath)
	assert.Equal(t, 3, env.KeyVersion)
	require.NotEmpty(t, lastEncCtx)

	decodedCtxBytes, err := base64.StdEncoding.DecodeString(lastEncCtx)
	require.NoError(t, err)
	expectedJSON, _ := json.Marshal(encCtx)
	assert.Equal(t, string(expectedJSON), string(decodedCtxBytes))

	// Valid decrypt succeeds with identical canonical context.
	plain, err := eng.DecryptWithAADAndContext(context.Background(), env, []byte("aad-1"), encCtx)
	require.NoError(t, err)
	assert.Equal(t, []byte("super-secret"), plain)
	assert.Equal(t, lastEncCtx, lastDecCtx)
	assert.Equal(t, "/v1/custom/transit/decrypt/scandrix-prd-key", lastPath)

	// Different repository_id context fails decryption.
	wrongCtx := map[string]string{
		"workspace_id":  "ws-1",
		"repository_id": "repo-other",
		"purpose":       PurposeRepoReadOnlyClone,
	}
	_, err = eng.DecryptWithAADAndContext(context.Background(), env, []byte("aad-1"), wrongCtx)
	require.Error(t, err)

	// Active version remaps PlatformFallbackKeyID to configured defaultKey.
	ver, err := prov.GetActiveVersion(context.Background(), PlatformFallbackKeyID)
	require.NoError(t, err)
	assert.Equal(t, 3, ver)
}

func TestVaultTransit_AppRoleLoginRenewAndRevocationRetry(t *testing.T) {
	var loginCount atomic.Int32
	var renewCount atomic.Int32
	var revokeNext atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "org/ns", r.Header.Get("X-Vault-Namespace"))
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/auth/custom-approle/login":
			assert.Empty(t, r.Header.Get("X-Vault-Token"))
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "role-123", body["role_id"])
			assert.Equal(t, "secret-456", body["secret_id"])
			n := loginCount.Add(1)
			tok := "tok-login-1"
			if n > 1 {
				tok = "tok-login-2"
			}
			_, _ = w.Write([]byte(`{"auth":{"client_token":"` + tok + `","lease_duration":120,"renewable":true}}`))
		case "/v1/auth/token/renew-self":
			assert.Equal(t, "tok-login-1", r.Header.Get("X-Vault-Token"))
			renewCount.Add(1)
			_, _ = w.Write([]byte(`{"auth":{"client_token":"tok-renewed","lease_duration":120,"renewable":true}}`))
		case "/v1/transit/encrypt/k1":
			tok := r.Header.Get("X-Vault-Token")
			if revokeNext.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
				return
			}
			assert.NotEmpty(t, tok)
			var body struct {
				Plaintext string `json:"plaintext"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			_, _ = w.Write([]byte(`{"data":{"ciphertext":"vault:v1:` + body.Plaintext + `","key_version":1}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	baseTime := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	var timeMu sync.Mutex
	curTime := baseTime

	prov, err := NewVaultTransitProvider(CloudKMSConfig{
		Endpoint:        srv.URL,
		Namespace:       "org/ns",
		AuthMountPath:   "custom-approle",
		AppRoleID:       "role-123",
		AppRoleSecretID: "secret-456",
		HTTPClient:      srv.Client(),
	})
	require.NoError(t, err)
	prov.now = func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return curTime
	}

	// Concurrent first calls trigger exactly one AppRole login.
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, e := prov.Encrypt(context.Background(), "k1", []byte("dek"))
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	assert.Equal(t, int32(1), loginCount.Load())
	assert.Equal(t, int32(0), renewCount.Load())

	// Advance inside 30s expiry skew window -> triggers renew-self instead of new login.
	timeMu.Lock()
	curTime = baseTime.Add(100 * time.Second)
	timeMu.Unlock()
	_, _, err = prov.Encrypt(context.Background(), "k1", []byte("dek-2"))
	require.NoError(t, err)
	assert.Equal(t, int32(1), loginCount.Load())
	assert.Equal(t, int32(1), renewCount.Load())

	// Simulated server-side revocation (HTTP 403) triggers single invalidation + re-login + retry.
	revokeNext.Store(true)
	_, _, err = prov.Encrypt(context.Background(), "k1", []byte("dek-3"))
	require.NoError(t, err)
	assert.Equal(t, int32(2), loginCount.Load())
}

func TestNewFallbackMasterKeyFromEnv_VaultSelection(t *testing.T) {
	t.Run("prefers Vault over KMS_MASTER_KEY when VAULT_ADDR is set", func(t *testing.T) {
		t.Setenv("KMS_MASTER_KEY", "static-key-should-not-win")
		t.Setenv("VAULT_ADDR", "https://vault.example.com:8200")
		t.Setenv("VAULT_TOKEN", "v-tok")
		t.Setenv("VAULT_NAMESPACE", "acme/stg")
		t.Setenv("VAULT_TRANSIT_MOUNT", "kms/transit")
		t.Setenv("VAULT_TRANSIT_KEY", "platform-key")
		t.Setenv("VAULT_TRANSIT_DERIVED", "true")

		prov, err := NewFallbackMasterKeyFromEnv("production")
		require.NoError(t, err)
		vp, ok := prov.(*VaultTransitProvider)
		require.True(t, ok, "expected *VaultTransitProvider")
		assert.Equal(t, "acme/stg", vp.namespace)
		assert.Equal(t, "kms/transit", vp.mountPath)
		assert.Equal(t, "platform-key", vp.defaultKey)
		assert.True(t, vp.derivedContext)
	})

	t.Run("fails closed when VAULT_ADDR has no credentials even if KMS_MASTER_KEY is set", func(t *testing.T) {
		t.Setenv("KMS_MASTER_KEY", "static-key-should-not-fallback")
		t.Setenv("VAULT_ADDR", "https://vault.example.com:8200")
		t.Setenv("VAULT_TOKEN", "")
		t.Setenv("VAULT_ROLE_ID", "")
		t.Setenv("VAULT_SECRET_ID", "")

		_, err := NewFallbackMasterKeyFromEnv("production")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "VAULT_ADDR")
	})

	t.Run("fails closed on invalid VAULT_TRANSIT_DERIVED", func(t *testing.T) {
		t.Setenv("VAULT_ADDR", "https://vault.example.com:8200")
		t.Setenv("VAULT_TOKEN", "v-tok")
		t.Setenv("VAULT_TRANSIT_DERIVED", "treu")

		_, err := NewFallbackMasterKeyFromEnv("production")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "VAULT_TRANSIT_DERIVED")
	})

	t.Run("accepts AppRole credentials without static VAULT_TOKEN", func(t *testing.T) {
		t.Setenv("VAULT_ADDR", "https://vault.example.com:8200")
		t.Setenv("VAULT_TOKEN", "")
		t.Setenv("VAULT_ROLE_ID", "role-1")
		t.Setenv("VAULT_SECRET_ID", "sec-1")
		t.Setenv("VAULT_APPROLE_MOUNT", "approle-scandrix")

		prov, err := NewFallbackMasterKeyFromEnv("production")
		require.NoError(t, err)
		vp, ok := prov.(*VaultTransitProvider)
		require.True(t, ok)
		assert.Equal(t, "approle-scandrix", vp.authMountPath)
		assert.True(t, vp.usesAppRole())
	})
}
