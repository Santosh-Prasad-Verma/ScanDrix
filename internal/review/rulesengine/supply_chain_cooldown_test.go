// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package rulesengine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractAddedDependenciesFromPatches(t *testing.T) {
	rawDiff := `diff --git a/go.mod b/go.mod
--- a/go.mod
+++ b/go.mod
@@ -5,2 +5,4 @@ require (
 	github.com/google/uuid v1.6.0
+	github.com/EvilOrg/fresh-lib v1.2.3
+	github.com/old/stable v0.9.0 // indirect
 )
diff --git a/package-lock.json b/package-lock.json
--- a/package-lock.json
+++ b/package-lock.json
@@ -10,3 +10,5 @@
     "node_modules/@acme/widget": {
+      "version": "2.4.1",
+      "integrity": "sha512-abc"
     }
diff --git a/pnpm-lock.yaml b/pnpm-lock.yaml
--- a/pnpm-lock.yaml
+++ b/pnpm-lock.yaml
@@ -2,0 +3,2 @@ packages:
+  '/@evil/pnpm-pkg@0.1.0(react@18.3.0)':
+    resolution: {integrity: sha512-xyz}
diff --git a/uv.lock b/uv.lock
--- a/uv.lock
+++ b/uv.lock
@@ -1,3 +1,4 @@
 [[package]]
 name = "fresh-py-pkg"
-version = "1.0.0"
+version = "1.0.1"
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	require.NoError(t, err)

	deps := ExtractAddedDependenciesFromPatches(patches)
	require.Len(t, deps, 5)

	byKey := make(map[string]DependencyCandidate, len(deps))
	for _, d := range deps {
		byKey[string(d.Ecosystem)+":"+d.Name+"@"+d.Version] = d
	}

	assert.Contains(t, byKey, "go:github.com/EvilOrg/fresh-lib@v1.2.3")
	assert.Contains(t, byKey, "go:github.com/old/stable@v0.9.0")
	assert.Contains(t, byKey, "npm:@acme/widget@2.4.1")
	assert.Contains(t, byKey, "npm:@evil/pnpm-pkg@0.1.0")
	assert.Contains(t, byKey, "pypi:fresh-py-pkg@1.0.1")
}

func TestSupplyChainCooldownChecker_FlagsFreshAndPassesMaturePackages(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github.com/!evil!org/fresh-lib/@v/v1.2.3.info":
			_, _ = w.Write([]byte(`{"Version":"v1.2.3","Time":"` + now.Add(-48*time.Hour).Format(time.RFC3339) + `"}`))
		case "/github.com/old/stable/@v/v0.9.0.info":
			_, _ = w.Write([]byte(`{"Version":"v0.9.0","Time":"` + now.Add(-30*24*time.Hour).Format(time.RFC3339) + `"}`))
		case "/@acme/widget":
			_, _ = w.Write([]byte(`{"time":{"2.4.1":"` + now.Add(-6*time.Hour).Format(time.RFC3339) + `"}}`))
		case "/pypi/fresh-py-pkg/1.0.1/json":
			_, _ = w.Write([]byte(`{"urls":[{"upload_time_iso_8601":"` + now.Add(-10*24*time.Hour).Format(time.RFC3339) + `"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	fetcher := NewHTTPPackageMetadataFetcher(
		WithFetcherHTTPClient(srv.Client()),
		WithRegistryBaseURLs(srv.URL, srv.URL, srv.URL),
	)
	checker := NewSupplyChainCooldownChecker(
		fetcher,
		WithCooldownClock(func() time.Time { return now }),
		WithCooldownWindow(5*24*time.Hour),
	)

	rawDiff := `diff --git a/go.mod b/go.mod
--- a/go.mod
+++ b/go.mod
@@ -4,1 +4,3 @@ require (
+	github.com/EvilOrg/fresh-lib v1.2.3
+	github.com/old/stable v0.9.0
diff --git a/package.json b/package.json
--- a/package.json
+++ b/package.json
@@ -4,0 +5,1 @@
+    "@acme/widget": "^2.4.1",
diff --git a/requirements.txt b/requirements.txt
--- a/requirements.txt
+++ b/requirements.txt
@@ -1,0 +1,1 @@
+fresh-py-pkg==1.0.1
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	require.NoError(t, err)

	rep := checker.EvaluatePatches(context.Background(), uuid.New(), uuid.New(), patches)
	assert.Equal(t, 4, rep.CheckedCount)
	assert.Empty(t, rep.SkippedReasons)
	require.Len(t, rep.Findings, 2)

	var gotGo, gotNPM bool
	for _, f := range rep.Findings {
		if f.FilePath == "go.mod" && strings.Contains(f.Title, "fresh-lib@v1.2.3") {
			gotGo = true
			assert.Equal(t, models.SeverityHigh, f.Severity)
		}
		if f.FilePath == "package.json" && strings.Contains(f.Title, "@acme/widget@2.4.1") {
			gotNPM = true
			assert.Equal(t, models.SeverityCritical, f.Severity)
		}
	}
	assert.True(t, gotGo, "expected Go fresh-lib cooldown finding")
	assert.True(t, gotNPM, "expected npm @acme/widget cooldown finding")
}

func TestSupplyChainCooldownChecker_ReportsLookupFailuresAndOfflineHonestly(t *testing.T) {
	t.Setenv("SCANDRIX_SUPPLY_CHAIN_COOLDOWN_OFFLINE", "true")
	checker := NewSupplyChainCooldownChecker(NewHTTPPackageMetadataFetcher())
	patches, err := diff.ParseUnifiedDiff(strings.NewReader("diff --git a/go.mod b/go.mod\n--- a/go.mod\n+++ b/go.mod\n@@ -1,0 +1,1 @@\n+require github.com/acme/pkg v1.0.0\n"))
	require.NoError(t, err)

	rep := checker.EvaluatePatches(context.Background(), uuid.New(), uuid.New(), patches)
	assert.Empty(t, rep.Findings)
	assert.Equal(t, 0, rep.CheckedCount)
	assert.Equal(t, "offline_mode_configured", rep.SkippedReasons["supply_chain_cooldown"])
}
