package sbom

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/provenance/intoto"
)

func TestGenerateSnapshot_FormatsDriftWarningAndDSSESignature(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	master := "unit-test-signing-key-secret"

	// 1. Missing lockfile detection (package.json without package-lock.json)
	missSnap, err := GenerateSnapshot(context.Background(), GenerateInput{
		WorkspaceID:   wsID,
		RepositoryID:  repoID,
		RepoNamespace: "acme/web",
		CommitSHA:     "abc111",
		Format:        FormatCycloneDX17,
		HeadFiles: map[string]string{
			"package.json": `{"dependencies":{"lodash":"4.17.21"}}`,
		},
		MasterKey: master,
	})
	if err != nil {
		t.Fatalf("GenerateSnapshot: %v", err)
	}
	if !missSnap.MissingLockfile {
		t.Fatalf("expected missing_lockfile warning when only package.json exists")
	}
	if missSnap.Document["specVersion"] != "1.7" {
		t.Fatalf("expected CycloneDX specVersion 1.7, got %v", missSnap.Document["specVersion"])
	}
	if missSnap.DSSEEnvelope == nil {
		t.Fatalf("expected real Ed25519 DSSE signature envelope")
	}

	// Verify DSSE signature cryptographically using tenant public key
	priv, pub, keyID := intoto.DeriveTenantKeypair(wsID, master)
	att := intoto.NewProvenanceAttestor(keyID, priv, pub)
	stmt, err := att.VerifyGenericEnvelope(missSnap.DSSEEnvelope, pub)
	if err != nil || stmt == nil {
		t.Fatalf("DSSE verification failed: %v", err)
	}

	// 2. SPDX 3.0.1 format + PR dependency drift
	spdxSnap, err := GenerateSnapshot(context.Background(), GenerateInput{
		WorkspaceID:   wsID,
		RepositoryID:  repoID,
		RepoNamespace: "acme/core",
		CommitSHA:     "def222",
		Format:        FormatSPDX301,
		HeadFiles: map[string]string{
			"go.mod": "module acme/core\nrequire (\n\tgithub.com/pkg/errors v0.9.1\n\tgithub.com/gin-gonic/gin v1.10.0\n)\n",
		},
		BaseComponents: []Component{
			{Name: "github.com/gin-gonic/gin", Version: "v1.9.1", Ecosystem: "golang", PURL: "pkg:golang/github.com/gin-gonic/gin@v1.9.1"},
		},
		MasterKey: master,
	})
	if err != nil {
		t.Fatalf("GenerateSnapshot spdx: %v", err)
	}
	if spdxSnap.MissingLockfile {
		t.Fatalf("did not expect missing_lockfile when go.mod exists")
	}
	if spdxSnap.Document["@context"] != "https://spdx.org/rdf/3.0.1/spdx-context.jsonld" {
		t.Fatalf("expected SPDX 3.0.1 JSON-LD @context, got %v", spdxSnap.Document["@context"])
	}
	if len(spdxSnap.Drift.Added) != 1 || len(spdxSnap.Drift.Upgraded) != 1 {
		t.Fatalf("expected 1 added + 1 upgraded dependency drift, got %+v", spdxSnap.Drift)
	}
}

func TestAnalyzeDependencies_OSVMalwareDistroAndReachability(t *testing.T) {
	// Mock HTTP OSV /v1/querybatch server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{
					"vulns": []map[string]any{
						{
							"id":      "GHSA-1111-2222-3333",
							"summary": "Reachable dependency vulnerability",
							"affected": []map[string]any{
								{"ranges": []map[string]any{{"events": []map[string]any{{"fixed": "1.2.5"}}}}},
							},
						},
					},
				},
				{
					"vulns": []map[string]any{
						{"id": "MAL-2026-9999", "summary": "Typosquatted credential stealer"},
					},
				},
				{
					"vulns": []map[string]any{
						{"id": "CVE-2025-1234", "summary": "Backported by Debian"},
					},
				},
			},
		})
	}))
	defer srv.Close()

	snap := &SBOMSnapshot{
		ID: uuid.New(),
		Components: []Component{
			{Name: "github.com/acme/vulnlib", Version: "1.2.0", Ecosystem: "golang", PURL: "pkg:golang/github.com/acme/vulnlib@1.2.0"},
			{Name: "evil-pkg", Version: "0.0.1", Ecosystem: "npm", PURL: "pkg:npm/evil-pkg@0.0.1"},
			{Name: "openssl", Version: "1.1.1w-0+deb11u2", Ecosystem: "deb", PURL: "pkg:deb/debian/openssl@1.1.1w-0+deb11u2"},
		},
	}
	repoFiles := map[string]string{
		"cmd/server/main.go": `package main
import "github.com/acme/vulnlib"
func main() {}
`,
	}

	osvClient := &HTTPOSVClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
	advs, unavail, err := AnalyzeDependencies(context.Background(), uuid.New(), uuid.New(), snap, repoFiles, osvClient)
	if err != nil || unavail != "" {
		t.Fatalf("AnalyzeDependencies failed: unavail=%s err=%v", unavail, err)
	}
	if len(advs) != 3 {
		t.Fatalf("expected 3 advisories, got %d", len(advs))
	}

	byID := make(map[string]DependencyAdvisory)
	for _, a := range advs {
		byID[a.AdvisoryID] = a
	}

	if a := byID["GHSA-1111-2222-3333"]; a.CodeGraphReachable == nil || !*a.CodeGraphReachable || a.VEXStatus != "affected" {
		t.Fatalf("expected reachable affected GHSA advisory, got %+v", a)
	}
	if m := byID["MAL-2026-9999"]; !m.IsMalware || m.SourceFeed != "openssf_malicious" || m.Severity != "critical" {
		t.Fatalf("expected OpenSSF MAL-* malware flagged critical, got %+v", m)
	}
	if d := byID["CVE-2025-1234"]; !d.DistroBackportFixed || d.VEXStatus != "not_affected" {
		t.Fatalf("expected Debian backport marked not_affected, got %+v", d)
	}

	bumps := BuildBumpPRPlans(advs)
	if len(bumps) != 1 || bumps[0].ToVersion != "1.2.5" {
		t.Fatalf("expected 1 bump PR plan to v1.2.5 for reachable GHSA, got %+v", bumps)
	}
}

func TestOSVStubHydrationTransitiveReachabilityAndMultiLockfiles(t *testing.T) {
	// Mock real OSV two-step flow: POST /v1/querybatch returns minimal stub {id}, GET /v1/vulns/{id} hydrates full fields.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/querybatch":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"vulns": []map[string]any{}}, // express (direct) has no CVE itself
					{"vulns": []map[string]any{{"id": "GHSA-trans-999", "modified": "2026-12-01T00:00:00Z"}}}, // transitive vuln!
				},
			})
		case r.URL.Path == "/v1/vulns/GHSA-trans-999":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                "GHSA-trans-999",
				"summary":           "ReDoS in transitive dep",
				"database_specific": map[string]string{"severity": "HIGH"},
				"affected": []map[string]any{
					{"ranges": []map[string]any{{"events": []map[string]any{{"fixed": "2.0.1"}}}}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Verify pnpm-lock, Cargo.lock, Gemfile.lock & package-lock transitive dependency chain parsing
	snap, err := GenerateSnapshot(context.Background(), GenerateInput{
		WorkspaceID:  uuid.New(),
		RepositoryID: uuid.New(),
		Format:       FormatCycloneDX16,
		HeadFiles: map[string]string{
			"package-lock.json": `{
				"dependencies": {
					"express": {"version": "4.19.0", "requires": {"qs": "6.5.0"}},
					"qs": {"version": "6.5.0"}
				}
			}`,
			"pnpm-lock.yaml": "packages:\n  /zod@3.23.0:\n",
			"Cargo.lock":     "[[package]]\nname = \"ring\"\nversion = \"0.17.8\"\n",
			"Gemfile.lock":   "GEM\n  specs:\n    rack (3.0.10)\n\n",
		},
	})
	if err != nil {
		t.Fatalf("GenerateSnapshot failed: %v", err)
	}
	if snap.MissingLockfile {
		t.Fatalf("did not expect missing_lockfile")
	}

	// Build transitive subset in deterministic order matching /v1/querybatch mock results: express then qs
	subSnap := &SBOMSnapshot{
		ID: snap.ID,
		Components: []Component{
			{Name: "express", Version: "4.19.0", Ecosystem: "npm", PURL: "pkg:npm/express@4.19.0", Direct: true, Dependencies: []string{"qs"}},
			{Name: "qs", Version: "6.5.0", Ecosystem: "npm", PURL: "pkg:npm/qs@6.5.0", Direct: false},
		},
	}
	repoFiles := map[string]string{
		"src/server.ts": `import express from "express";`,
	}
	client := &HTTPOSVClient{
		Endpoint:          srv.URL + "/v1/querybatch",
		VulnDetailBaseURL: srv.URL + "/v1/vulns",
		HTTPClient:        srv.Client(),
	}
	advs, _, err := AnalyzeDependencies(context.Background(), uuid.New(), uuid.New(), subSnap, repoFiles, client)
	if err != nil || len(advs) != 1 {
		t.Fatalf("AnalyzeDependencies failed: err=%v advs=%+v", err, advs)
	}
	if advs[0].Summary != "ReDoS in transitive dep" || advs[0].Severity != "high" || advs[0].FixedVersion != "2.0.1" {
		t.Fatalf("expected hydrated OSV /v1/vulns details, got %+v", advs[0])
	}
	if advs[0].CodeGraphReachable == nil || !*advs[0].CodeGraphReachable || advs[0].VEXStatus != "affected" {
		t.Fatalf("expected transitive reachable dependency marked affected via express -> qs, got %+v", advs[0])
	}
}
