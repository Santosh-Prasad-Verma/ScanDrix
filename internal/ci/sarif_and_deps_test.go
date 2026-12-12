package ci

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSARIFUploaderAndDependencySnapshotSubmitter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer gh-tok", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/repos/acme/api/code-scanning/sarifs":
			var body struct {
				Sarif    string `json:"sarif"`
				ToolName string `json:"tool_name"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "ScanDrix", body.ToolName)
			rawGz, err := base64.StdEncoding.DecodeString(body.Sarif)
			require.NoError(t, err)
			zr, err := gzip.NewReader(bytes.NewReader(rawGz))
			require.NoError(t, err)
			unzipped, err := io.ReadAll(zr)
			require.NoError(t, err)
			assert.Contains(t, string(unzipped), "2.1.0")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"sarif-job-1"}`))

		case "/repos/acme/api/dependency-graph/snapshots":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Contains(t, body, "manifests")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":99,"result":"ACCEPTED"}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	up := NewSARIFUploader(srv.Client())
	id, err := up.UploadSARIF(context.Background(), SARIFUploadInput{
		Owner:      "acme",
		Repo:       "api",
		CommitSHA:  "abc123",
		Ref:        "refs/heads/main",
		Token:      "gh-tok",
		BaseAPIURL: srv.URL,
		Report:     SARIFReport{Version: "2.1.0"},
	})
	require.NoError(t, err)
	assert.Equal(t, "sarif-job-1", id)

	dep := NewDependencyGraphSubmitter(srv.Client())
	res, err := dep.SubmitSnapshot(context.Background(), DependencySnapshotInput{
		Owner:        "acme",
		Repo:         "api",
		SHA:          "abc123",
		Ref:          "refs/heads/main",
		Token:        "gh-tok",
		ManifestPath: "go.mod",
		BaseAPIURL:   srv.URL,
		Resolved: map[string]DependencyNode{
			"pkg:golang/github.com/google/uuid@v1.6.0": {
				PackageURL:   "pkg:golang/github.com/google/uuid@v1.6.0",
				Relationship: "direct",
				Scope:        "runtime",
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "ACCEPTED", res)
}
