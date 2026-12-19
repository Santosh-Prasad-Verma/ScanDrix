package kms_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingKMSProvider struct {
	err error
}

func (f *failingKMSProvider) Encrypt(context.Context, string, []byte) ([]byte, int, error) {
	return nil, 0, f.err
}
func (f *failingKMSProvider) Decrypt(context.Context, string, int, []byte) ([]byte, error) {
	return nil, f.err
}
func (f *failingKMSProvider) Rotate(context.Context, string) (int, error) { return 0, f.err }
func (f *failingKMSProvider) GetActiveVersion(context.Context, string) (int, error) {
	return 0, f.err
}

func TestEncryptAndDecryptWithTenantKMS_EnforcesAADAndRevocation(t *testing.T) {
	ctx := context.Background()
	store := kms.NewMemKMSBindingStore()
	fallback, err := kms.NewLocalMemoryKMS(kms.PlatformFallbackKeyID)
	require.NoError(t, err)
	tenantProv, err := kms.NewLocalMemoryKMS("tenant-cmek-key")
	require.NoError(t, err)

	wsTenant := uuid.New()
	wsOther := uuid.New()
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		Active:      true,
	})
	require.NoError(t, err)

	failFactory := false
	failDecrypt := false
	router := kms.NewTenantKMSRouter(store, fallback, func(b kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		if failFactory {
			return nil, errors.New("cloud KMS endpoint unreachable")
		}
		if failDecrypt {
			return &failingKMSProvider{err: errors.New("AccessDeniedException: key disabled")}, nil
		}
		return tenantProv, nil
	})
	defer router.Stop()

	plaintext := "sk-live-customer-byok-secret-012345"
	cipherText, err := kms.EncryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, plaintext)
	require.NoError(t, err)
	assert.True(t, kms.IsTenantKMSEnvelope(cipherText))

	// Valid decrypt under matching tenant + purpose
	dec, err := kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.NoError(t, err)
	assert.Equal(t, plaintext, dec)

	// Cross-workspace AAD isolation: decrypting under wsOther must fail closed
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsOther, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)

	// Purpose AAD isolation: decrypting as integration token must fail closed
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeIntegrationToken, cipherText)
	require.Error(t, err)

	// Tampered metadata attempting downgrade to platform must still fail GCM AAD check or binding check
	var tampered kms.EncryptedEnvelope
	require.NoError(t, json.Unmarshal([]byte(cipherText), &tampered))
	tampered.Provider = "platform"
	tampered.WorkspaceID = wsOther.String()
	tamperedBytes, _ := json.Marshal(tampered)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsOther, kms.PurposeBYOKSecret, string(tamperedBytes))
	require.Error(t, err)

	// Corruption at upstream KMS provider must fail closed (no downgrade to platform fallback)
	failDecrypt = true
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		KeyVersion:  2,
		Active:      true,
	})
	require.NoError(t, err)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)
	failDecrypt = false

	// Factory failure must fail closed
	failFactory = true
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		KeyVersion:  3,
		Active:      true,
	})
	require.NoError(t, err)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)
	failFactory = false

	// Revoking binding (Active=false) MUST immediately block decryption without explicit cache invalidation
	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsTenant,
		Provider:    "aws_kms",
		KeyURI:      "tenant-cmek-key",
		KeyVersion:  3,
		Active:      false,
	})
	require.NoError(t, err)
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsTenant, kms.PurposeBYOKSecret, cipherText)
	require.Error(t, err)
	assert.ErrorIs(t, err, kms.ErrTenantKMSRevoked)

	// Even a platform-sealed envelope fails closed when tenant has an inactive/revoked CMK binding,
	// whereas an unbound workspace (wsOther) seals and unseals via platform fallback cleanly.
	platCipher, err := kms.EncryptWithTenantKMS(ctx, router, wsOther, kms.PurposeIntegrationToken, "ghp_platform_tok")
	require.NoError(t, err)
	assert.True(t, strings.Contains(platCipher, `"provider":"platform"`))
	platPlain, err := kms.DecryptWithTenantKMS(ctx, router, wsOther, kms.PurposeIntegrationToken, platCipher)
	require.NoError(t, err)
	assert.Equal(t, "ghp_platform_tok", platPlain)
}

func TestEncryptAndDecryptRepoSecretWithTenantKMS_EnforcesRepoAndAWSKMSContext(t *testing.T) {
	ctx := context.Background()
	store := kms.NewMemKMSBindingStore()
	fallback, err := kms.NewLocalMemoryKMS(kms.PlatformFallbackKeyID)
	require.NoError(t, err)

	wsID := uuid.New()
	repoA := uuid.New()
	repoB := uuid.New()

	var encryptCtxSeen []map[string]string
	var decryptCtxSeen []map[string]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		var body struct {
			Plaintext         string            `json:"Plaintext"`
			CiphertextBlob    string            `json:"CiphertextBlob"`
			EncryptionContext map[string]string `json:"EncryptionContext"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")
		switch target {
		case "TrentService.Encrypt":
			encryptCtxSeen = append(encryptCtxSeen, body.EncryptionContext)
			encCtxJSON, _ := json.Marshal(body.EncryptionContext)
			wrapped := base64.StdEncoding.EncodeToString([]byte(string(encCtxJSON) + "::" + body.Plaintext))
			_ = json.NewEncoder(w).Encode(map[string]string{"CiphertextBlob": wrapped})
		case "TrentService.Decrypt":
			decryptCtxSeen = append(decryptCtxSeen, body.EncryptionContext)
			raw, dErr := base64.StdEncoding.DecodeString(body.CiphertextBlob)
			require.NoError(t, dErr)
			parts := strings.SplitN(string(raw), "::", 2)
			require.Len(t, parts, 2)
			var origCtx map[string]string
			require.NoError(t, json.Unmarshal([]byte(parts[0]), &origCtx))
			if !reflect.DeepEqual(origCtx, body.EncryptionContext) {
				http.Error(w, `{"__type":"InvalidCiphertextException"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"Plaintext": parts[1]})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	_, err = store.UpsertBinding(ctx, kms.TenantKMSBinding{
		WorkspaceID: wsID,
		Provider:    "aws_kms",
		KeyURI:      "arn:aws:kms:us-east-1:111122223333:key/repo-cmek",
		Active:      true,
	})
	require.NoError(t, err)

	awsProv, err := kms.NewAWSKMSProvider(kms.CloudKMSConfig{
		Provider:   "aws_kms",
		Region:     "us-east-1",
		Endpoint:   srv.URL,
		AccessKey:  "AKIA_TEST_KEY",
		SecretKey:  "secret-test-key",
		HTTPClient: srv.Client(),
	})
	require.NoError(t, err)

	router := kms.NewTenantKMSRouter(store, fallback, func(kms.TenantKMSBinding) (kms.MasterKeyProvider, error) {
		return awsProv, nil
	})
	defer router.Stop()

	sealed, err := kms.EncryptRepoSecretWithTenantKMS(ctx, router, wsID, repoA, kms.PurposeRepoReadOnlyClone, "glpat-ro-only-repoA")
	require.NoError(t, err)
	require.Len(t, encryptCtxSeen, 1)
	assert.Equal(t, map[string]string{
		"workspace_id":  wsID.String(),
		"repository_id": repoA.String(),
		"purpose":       kms.PurposeRepoReadOnlyClone,
	}, encryptCtxSeen[0])

	// Valid decrypt under matching (wsID, repoA)
	plain, err := kms.DecryptRepoSecretWithTenantKMS(ctx, router, wsID, repoA, kms.PurposeRepoReadOnlyClone, sealed)
	require.NoError(t, err)
	assert.Equal(t, "glpat-ro-only-repoA", plain)
	require.Len(t, decryptCtxSeen, 1)
	assert.Equal(t, encryptCtxSeen[0], decryptCtxSeen[0])

	// Wrong repo_id must fail closed before/at AAD & context verification
	_, err = kms.DecryptRepoSecretWithTenantKMS(ctx, router, wsID, repoB, kms.PurposeRepoReadOnlyClone, sealed)
	require.ErrorIs(t, err, kms.ErrTenantKMSMismatch)

	// Workspace-only decrypt must fail closed on repo-bound envelope
	_, err = kms.DecryptWithTenantKMS(ctx, router, wsID, kms.PurposeRepoReadOnlyClone, sealed)
	require.ErrorIs(t, err, kms.ErrTenantKMSMismatch)

	// Tampered repository_id metadata still fails AES-GCM AAD + AWS KMS EncryptionContext
	var env kms.EncryptedEnvelope
	require.NoError(t, json.Unmarshal([]byte(sealed), &env))
	env.RepositoryID = repoB.String()
	tampered, _ := json.Marshal(env)
	_, err = kms.DecryptRepoSecretWithTenantKMS(ctx, router, wsID, repoB, kms.PurposeRepoReadOnlyClone, string(tampered))
	require.Error(t, err)
}
