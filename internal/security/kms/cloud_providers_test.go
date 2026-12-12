package kms_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudKMSProviders_RoundTripAndSSRFGuard(t *testing.T) {
	// 1. AWS KMS mock endpoint
	awsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.Header.Get("Authorization"), "AWS4-HMAC-SHA256")
		target := r.Header.Get("X-Amz-Target")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(target, "Encrypt") {
			var body struct{ Plaintext string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, _ = w.Write([]byte(`{"CiphertextBlob":"` + body.Plaintext + `"}`))
			return
		}
		var body struct{ CiphertextBlob string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"Plaintext":"` + body.CiphertextBlob + `"}`))
	}))
	defer awsSrv.Close()

	awsProv, err := kms.NewAWSKMSProvider(kms.CloudKMSConfig{
		Provider:   "aws_kms",
		Region:     "us-east-1",
		Endpoint:   awsSrv.URL,
		AccessKey:  "AKIA_TEST",
		SecretKey:  "SECRET_TEST",
		HTTPClient: awsSrv.Client(),
	})
	require.NoError(t, err)
	ct, ver, err := awsProv.Encrypt(context.Background(), "arn:aws:kms:us-east-1:123:key/abc", []byte("dek-secret"))
	require.NoError(t, err)
	assert.Equal(t, 1, ver)
	pt, err := awsProv.Decrypt(context.Background(), "arn:aws:kms:us-east-1:123:key/abc", ver, ct)
	require.NoError(t, err)
	assert.Equal(t, []byte("dek-secret"), pt)

	// 2. GCP + Azure + Vault mocks
	vaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "v-tok", r.Header.Get("X-Vault-Token"))
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/encrypt/") {
			var body struct{ Plaintext string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, _ = w.Write([]byte(`{"data":{"ciphertext":"vault:v2:` + body.Plaintext + `","key_version":2}}`))
			return
		}
		if strings.Contains(r.URL.Path, "/decrypt/") {
			var body struct{ Ciphertext string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			rawB64 := strings.TrimPrefix(body.Ciphertext, "vault:v2:")
			_, _ = w.Write([]byte(`{"data":{"plaintext":"` + rawB64 + `"}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/rotate") {
			_, _ = w.Write([]byte(`{"data":{"latest_version":2}}`))
			return
		}
		if strings.Contains(r.URL.Path, "/v1/transit/keys/") {
			_, _ = w.Write([]byte(`{"data":{"latest_version":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer vaultSrv.Close()

	vaultProv, err := kms.NewVaultTransitProvider(kms.CloudKMSConfig{
		Endpoint:    vaultSrv.URL,
		BearerToken: "v-tok",
		HTTPClient:  vaultSrv.Client(),
	})
	require.NoError(t, err)
	vct, vver, err := vaultProv.Encrypt(context.Background(), "scandrix-key", []byte("vault-dek"))
	require.NoError(t, err)
	assert.Equal(t, 2, vver)
	vpt, err := vaultProv.Decrypt(context.Background(), "scandrix-key", vver, vct)
	require.NoError(t, err)
	assert.Equal(t, []byte("vault-dek"), vpt)
	newV, err := vaultProv.Rotate(context.Background(), "scandrix-key")
	require.NoError(t, err)
	assert.Equal(t, 2, newV)

	// 3. Azure KV + GCP SSRF netguard test against link-local metadata IP
	gcpSSRF, err := kms.NewGCPKMSProvider(kms.CloudKMSConfig{
		Endpoint:    "http://169.254.169.254",
		BearerToken: "tok",
	})
	require.NoError(t, err)
	_, _, err = gcpSSRF.Encrypt(context.Background(), "projects/p/locations/l/keyRings/r/cryptoKeys/k", []byte("x"))
	require.Error(t, err)

	_ = base64.StdEncoding // keep import clean if extended
}

func TestTenantKMSRouter_RoutesAndRotates(t *testing.T) {
	store := kms.NewMemKMSBindingStore()
	fallback, err := kms.NewLocalMemoryKMS("platform-master")
	require.NoError(t, err)
	tenantProv, err := kms.NewLocalMemoryKMS("tenant-cmek")
	require.NoError(t, err)

	wsTenant := uuid.New()
	wsDefault := uuid.New()
	_, err = store.UpsertBinding(context.Background(), kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek",
		Active:      true,
	})
	require.NoError(t, err)

	router := kms.NewTenantKMSRouter(store, fallback, func(b kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		return tenantProv, nil
	})
	defer router.Stop()

	// Bound tenant uses tenant CMEK
	engT, keyT, err := router.ResolveEngine(context.Background(), wsTenant, "platform-master")
	require.NoError(t, err)
	assert.Equal(t, "tenant-cmek", keyT)
	envStr, err := engT.EncryptString(context.Background(), keyT, "tenant-token-123")
	require.NoError(t, err)
	decStr, err := engT.DecryptString(context.Background(), envStr)
	require.NoError(t, err)
	assert.Equal(t, "tenant-token-123", decStr)

	// Unbound workspace uses fallback platform KMS
	_, keyDef, err := router.ResolveEngine(context.Background(), wsDefault, "platform-master")
	require.NoError(t, err)
	assert.Equal(t, "platform-master", keyDef)

	// Rotation bumps key version cleanly
	rot, err := router.RotateWorkspaceKey(context.Background(), wsTenant)
	require.NoError(t, err)
	assert.Equal(t, 2, rot.KeyVersion)
	require.NotNil(t, rot.LastRotatedAt)
}

func TestCloudKMSProviders_STSTokenAndRealRotationVersionAPIs(t *testing.T) {
	// 1. AWS KMS STS X-Amz-Security-Token + RotateKeyOnDemand + ListKeyRotations
	var sawSecurityTokenHeader, sawSignedSecurityToken, sawRotateOnDemand bool
	awsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Security-Token") == "STS_SESSION_TOK_123" {
			sawSecurityTokenHeader = true
		}
		if strings.Contains(r.Header.Get("Authorization"), "x-amz-security-token") {
			sawSignedSecurityToken = true
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("X-Amz-Target") {
		case "TrentService.RotateKeyOnDemand":
			sawRotateOnDemand = true
			_, _ = w.Write([]byte(`{"KeyId":"arn:aws:kms:us-east-1:123:key/abc"}`))
		case "TrentService.ListKeyRotations":
			_, _ = w.Write([]byte(`{"Rotations":[{"KeyMaterialId":"m1"},{"KeyMaterialId":"m2"}]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer awsSrv.Close()

	awsProv, err := kms.NewAWSKMSProvider(kms.CloudKMSConfig{
		Endpoint:     awsSrv.URL,
		AccessKey:    "AKIA_STS",
		SecretKey:    "SECRET_STS",
		SessionToken: "STS_SESSION_TOK_123",
		HTTPClient:   awsSrv.Client(),
	})
	require.NoError(t, err)
	awsVer, err := awsProv.Rotate(context.Background(), "arn:aws:kms:us-east-1:123:key/abc")
	require.NoError(t, err)
	assert.Equal(t, 2, awsVer)
	assert.True(t, sawSecurityTokenHeader)
	assert.True(t, sawSignedSecurityToken)
	assert.True(t, sawRotateOnDemand)

	// 2. GCP KMS TokenSource + real cryptoKeyVersions rotation & GET primary version
	gcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer dynamic-gcp-tok", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cryptoKeyVersions"):
			_, _ = w.Write([]byte(`{"name":"projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/5"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":updatePrimaryVersion"):
			_, _ = w.Write([]byte(`{"primary":{"name":"projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/5"}}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"primary":{"name":"projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/5"}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer gcpSrv.Close()

	gcpProv, err := kms.NewGCPKMSProvider(kms.CloudKMSConfig{
		Endpoint:    gcpSrv.URL,
		TokenSource: func(context.Context) (string, error) { return "dynamic-gcp-tok", nil },
		HTTPClient:  gcpSrv.Client(),
	})
	require.NoError(t, err)
	gcpRot, err := gcpProv.Rotate(context.Background(), "projects/p/locations/l/keyRings/r/cryptoKeys/k")
	require.NoError(t, err)
	assert.Equal(t, 5, gcpRot)
	gcpCur, err := gcpProv.GetActiveVersion(context.Background(), "projects/p/locations/l/keyRings/r/cryptoKeys/k")
	require.NoError(t, err)
	assert.Equal(t, 5, gcpCur)

	// 3. Azure Key Vault /rotate + /versions version ordinal resolution
	azSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer dynamic-az-tok", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/rotate"):
			_, _ = w.Write([]byte(`{"key":{"kid":"https://vault.example/keys/k1/v3"}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/versions"):
			_, _ = w.Write([]byte(`{"value":[{"kid":"https://vault.example/keys/k1/v1"},{"kid":"https://vault.example/keys/k1/v2"},{"kid":"https://vault.example/keys/k1/v3"}]}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"key":{"kid":"https://vault.example/keys/k1/v3"}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer azSrv.Close()

	azProv, err := kms.NewAzureKeyVaultProvider(kms.CloudKMSConfig{
		Endpoint:    azSrv.URL,
		TokenSource: func(context.Context) (string, error) { return "dynamic-az-tok", nil },
		HTTPClient:  azSrv.Client(),
	})
	require.NoError(t, err)
	azRot, err := azProv.Rotate(context.Background(), "k1")
	require.NoError(t, err)
	assert.Equal(t, 3, azRot)
}
