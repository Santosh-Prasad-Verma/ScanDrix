// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/rulesengine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOrchestrator_RunStaticAndASTAnalysis_FlagsCooldownPackages(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github.com/brand/new-mod/@v/v0.1.0.info":
			_, _ = w.Write([]byte(`{"Version":"v0.1.0","Time":"` + now.Add(-12*time.Hour).Format(time.RFC3339) + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	fetcher := rulesengine.NewHTTPPackageMetadataFetcher(
		rulesengine.WithFetcherHTTPClient(srv.Client()),
		rulesengine.WithRegistryBaseURLs(srv.URL, srv.URL, srv.URL),
	)
	checker := rulesengine.NewSupplyChainCooldownChecker(
		fetcher,
		rulesengine.WithCooldownClock(func() time.Time { return now }),
		rulesengine.WithCooldownWindow(5*24*time.Hour),
	)

	orch := NewOrchestrator(nil, nil, nil, nil)
	orch.SetSupplyChainChecker(checker)

	rawDiff := "diff --git a/go.mod b/go.mod\n--- a/go.mod\n+++ b/go.mod\n@@ -1,0 +1,1 @@\n+require github.com/brand/new-mod v0.1.0\n"
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	require.NoError(t, err)

	findings := orch.runStaticAndASTAnalysis(context.Background(), ExecutionTask{
		ReviewID:    uuid.New(),
		WorkspaceID: uuid.New(),
	}, patches, nil)

	require.Len(t, findings, 1)
	assert.Equal(t, "go.mod", findings[0].FilePath)
	assert.Contains(t, findings[0].Title, "github.com/brand/new-mod@v0.1.0")
}
