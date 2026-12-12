package warehouse

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func generateTestServiceAccountJSON(t *testing.T, tokenURI string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	privBytes := x509.MarshalPKCS1PrivateKey(key)
	privPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: privBytes,
	})

	payload, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "valid-gcp-project-123",
		"client_email": "scandrix@valid-gcp-project-123.iam.gserviceaccount.com",
		"private_key":  string(privPEM),
		"token_uri":    tokenURI,
	})
	require.NoError(t, err)
	return string(payload)
}

func TestSnowflakeDriver_BlocksSSRFAndAccountInjection(t *testing.T) {
	driver := NewSnowflakeDriver(nil)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	maliciousAccounts := []string{
		"169.254.169.254/latest/meta-data#",
		"127.0.0.1:8080/evil#",
		"foo@10.0.1.5",
		"http://10.0.1.5",
		"evil.com?x=1#",
		"account/../internal",
		"bad account whitespace",
	}

	for _, acct := range maliciousAccounts {
		t.Run(acct, func(t *testing.T) {
			cfg := &WarehouseConfig{
				Type:               WarehouseTypeSnowflake,
				SnowflakeAccount:   acct,
				SnowflakeWarehouse: "ANALYTICS_WH",
				SnowflakeDatabase:  "CORP_DW",
				SnowflakeSchema:    "SCANDRIX",
				SnowflakeUsername:  "USER",
				SnowflakePassword:  "secret-token",
			}

			res, err := driver.TestConnection(context.Background(), cfg)
			require.Error(t, err, "expected TestConnection to reject malicious account %q", acct)
			if res != nil {
				assert.False(t, res.Success)
			}

			batch := &WarehouseBatch{
				WorkspaceID: uuid.New(),
				PRs:         []PRRecord{{ID: "pr-1", PRNumber: 1, CreatedAt: time.Now()}},
			}
			_, expErr := driver.ExportBatch(context.Background(), cfg, batch)
			require.Error(t, expErr, "expected ExportBatch to reject malicious account %q", acct)
		})
	}
	assert.Zero(t, hits.Load())
}

func TestBigQueryDriver_BlocksSSRFInProjectDatasetAndTokenURI(t *testing.T) {
	driver := NewBigQueryDriver(nil)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"access_token":"stolen-token"}`))
	}))
	defer srv.Close()

	saLoopback := generateTestServiceAccountJSON(t, srv.URL+"/latest/meta-data")
	saMetadata := generateTestServiceAccountJSON(t, "http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token")
	saPrivate := generateTestServiceAccountJSON(t, "https://10.0.1.5/token")

	t.Run("rejects loopback token_uri without dialing", func(t *testing.T) {
		cfg := &WarehouseConfig{
			Type:                       WarehouseTypeBigQuery,
			BigQueryProjectID:          "valid-gcp-project-123",
			BigQueryDatasetID:          "scandrix_dataset",
			BigQueryServiceAccountJSON: saLoopback,
		}
		res, err := driver.TestConnection(context.Background(), cfg)
		require.Error(t, err)
		if res != nil {
			assert.False(t, res.Success)
		}
		assert.Zero(t, hits.Load(), "driver must reject loopback token_uri before sending JWT assertion")

		batch := &WarehouseBatch{
			WorkspaceID: uuid.New(),
			PRs:         []PRRecord{{ID: "pr-1", PRNumber: 1, CreatedAt: time.Now()}},
		}
		_, expErr := driver.ExportBatch(context.Background(), cfg, batch)
		require.Error(t, expErr)
		assert.Zero(t, hits.Load(), "ExportBatch must reject loopback token_uri before dialing")
	})

	t.Run("rejects metadata and RFC1918 token_uri", func(t *testing.T) {
		for _, saJSON := range []string{saMetadata, saPrivate} {
			cfg := &WarehouseConfig{
				Type:                       WarehouseTypeBigQuery,
				BigQueryProjectID:          "valid-gcp-project-123",
				BigQueryDatasetID:          "scandrix_dataset",
				BigQueryServiceAccountJSON: saJSON,
			}
			res, err := driver.TestConnection(context.Background(), cfg)
			require.Error(t, err)
			if res != nil {
				assert.False(t, res.Success)
			}
		}
	})

	t.Run("rejects path injection in project or dataset ID", func(t *testing.T) {
		cases := []struct {
			project string
			dataset string
		}{
			{"proj/../../evil", "valid_ds"},
			{"proj?evil=1#", "valid_ds"},
			{"valid-gcp-project-123", "ds/../other"},
			{"valid-gcp-project-123", "ds@evil.com"},
		}
		for _, tc := range cases {
			cfg := &WarehouseConfig{
				Type:              WarehouseTypeBigQuery,
				BigQueryProjectID: tc.project,
				BigQueryDatasetID: tc.dataset,
			}
			_, err := driver.TestConnection(context.Background(), cfg)
			require.Error(t, err, "expected error for project=%q dataset=%q", tc.project, tc.dataset)
		}
	})
}
