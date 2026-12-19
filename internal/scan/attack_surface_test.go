package scan

import "testing"

func TestBuildAttackSurfaceGraph_FiveLanesAndSiblingOutliers(t *testing.T) {
	files := []ScannedFile{
		{
			RelativePath: "internal/api/controllers/admin_controller.go",
			Content: `package controllers
func MountRoutes(r Router) {
	r.Get("/admin/users", RequirePolicy(handleUsers))
	r.Post("/admin/roles", RequirePolicy(handleRoles))
	r.Delete("/admin/keys", RequirePolicy(handleKeys))
	r.Post("/admin/impersonate", handleImpersonateUnprotected)
}
`,
		},
		{
			RelativePath: "internal/enterprise/rbac/policy.go",
			Content:      "package rbac\nfunc RequirePolicy() {}\n",
		},
		{
			RelativePath: "internal/database/users_repository.go",
			Content:      "package database\nfunc Load() { client.ExecWithTenant() }\n",
		},
		{
			RelativePath: "internal/webhooks/dispatcher.go",
			Content:      "package webhooks\nfunc Dispatch() { http.NewRequest(\"POST\", url, nil) }\n",
		},
		{
			RelativePath: "internal/api/services/deep_scan_runner.go",
			Content:      "package services\nfunc Run() {}\n",
		},
	}

	nodes, edges := BuildAttackSurfaceGraph(files, nil)
	lanes := make(map[AttackSurfaceLane]int)
	var outlierFound bool
	for _, n := range nodes {
		lanes[n.Lane]++
		if n.RoutePattern == "/admin/impersonate" {
			if !n.IsOutlier {
				t.Fatalf("expected /admin/impersonate missing RequirePolicy to be flagged as sibling outlier: %+v", n)
			}
			outlierFound = true
		}
		if n.RoutePattern == "/admin/users" && n.IsOutlier {
			t.Fatalf("did not expect protected route /admin/users to be flagged as outlier: %+v", n)
		}
	}
	for _, lane := range []AttackSurfaceLane{LaneInternetIngress, LaneAuthIdentity, LaneDataStores, LaneEgressWebhooks, LaneBackgroundJobs} {
		if lanes[lane] == 0 {
			t.Fatalf("expected nodes in lane %s, got map %+v", lane, lanes)
		}
	}
	if !outlierFound {
		t.Fatalf("expected sibling-route outlier detection on /admin/impersonate")
	}
	if len(edges) == 0 {
		t.Fatalf("expected attack surface edges across lanes")
	}
}

func TestNormalizedASTHash_DriftReopensLearningsAndTriggersDelta(t *testing.T) {
	orig := `package api
// comment v1
func ValidateToken(tok string) bool {
	return tok != ""
}
`
	cosmetic := `package api

// updated comment v2 with extra blank lines
func ValidateToken(tok string) bool { return tok != "" }
`
	modified := `package api
func ValidateToken(tok string) bool {
	return true
}
`
	hOrig := NormalizedASTHash("internal/api/auth.go", orig)
	hCosmetic := NormalizedASTHash("internal/api/auth.go", cosmetic)
	hMod := NormalizedASTHash("internal/api/auth.go", modified)

	if hOrig != hCosmetic {
		t.Fatalf("expected comment/whitespace changes to keep identical AST hash (%s vs %s)", hOrig, hCosmetic)
	}
	if hOrig == hMod {
		t.Fatalf("expected semantic change to produce different AST hash")
	}

	staleNodes, reopened, triggers := EvaluateNodeAndLearningDrift(
		[]AttackSurfaceNode{
			{NodeKey: "auth:internal/api/auth.go", FilePath: "internal/api/auth.go", ASTHash: hOrig, FreshnessStatus: "verified"},
		},
		[]SecurityLearning{
			{ID: "l1", FilePath: "internal/api/auth.go", ASTHash: hOrig, Status: "active", Verdict: "false_positive"},
		},
		map[string]string{"internal/api/auth.go": hMod},
	)
	if len(staleNodes) != 1 || staleNodes[0].FreshnessStatus != "stale" {
		t.Fatalf("expected node transitioned verified -> stale, got %+v", staleNodes)
	}
	if len(triggers) != 1 {
		t.Fatalf("expected 1 automated Delta trigger on verified -> stale drift, got %d", len(triggers))
	}
	if len(reopened) != 1 || reopened[0].Status != "reopened_stale" {
		t.Fatalf("expected active security learning reopened on ast_hash drift, got %+v", reopened)
	}
}

func TestBuildAttackSurfaceGraph_GroupMiddlewareAndURLStringHash(t *testing.T) {
	files := []ScannedFile{
		{
			RelativePath: "internal/api/router.go",
			Content: `package api
func MountProtected(r Router) {
	r.Group(func(authGroup chi.Router) {
		authGroup.Use(cfg.AuthService.Middleware)
		authGroup.Get("/v1/a", handleA)
		authGroup.Get("/v1/b", handleB)
		authGroup.Get("/v1/c", handleC)
	})
}
`,
		},
	}

	nodes, _ := BuildAttackSurfaceGraph(files, nil)
	if len(nodes) != 3 {
		t.Fatalf("expected 3 grouped ingress routes, got %d", len(nodes))
	}
	for _, n := range nodes {
		if n.IsOutlier {
			t.Fatalf("did not expect grouped route %s inheriting authGroup.Use to be flagged as outlier: %+v", n.RoutePattern, n)
		}
		hasAuth := false
		for _, c := range n.Controls {
			if c == "auth_middleware" {
				hasAuth = true
			}
		}
		if !hasAuth {
			t.Fatalf("expected route %s to inherit auth_middleware from authGroup.Use, got controls=%v", n.RoutePattern, n.Controls)
		}
	}

	tsA := `const ep = "https://api.example.com/v1#users"; // keep url intact
this.#clientSecret = ep;`
	tsAComment := `const ep = "https://api.example.com/v1#users";
// another comment line
this.#clientSecret = ep;`
	tsB := `const ep = "https://evil.example.com/v1#users";
this.#clientSecret = ep;`

	hA := NormalizedASTHash("src/client.ts", tsA)
	hAComment := NormalizedASTHash("src/client.ts", tsAComment)
	hB := NormalizedASTHash("src/client.ts", tsB)
	if hA != hAComment {
		t.Fatalf("expected TS comment edit to keep identical AST hash (%s vs %s)", hA, hAComment)
	}
	if hA == hB {
		t.Fatalf("expected change inside URL string literal after // and # to alter AST hash")
	}
}
