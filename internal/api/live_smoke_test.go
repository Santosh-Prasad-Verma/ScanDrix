package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/api"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
)

func TestLiveRouterAndCLI_E2E_Neon(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to run full live Router + CLI + Neon E2E smoke test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	dbClient, err := database.NewClient(ctx, dsn)
	if err != nil {
		t.Fatalf("connect Neon: %v", err)
	}
	defer dbClient.Close()
	repo := database.NewRepository(dbClient)

	wsID := uuid.New()
	userID := uuid.New()
	email := "live-e2e-" + userID.String()[:8] + "@scandrix.test"
	t.Cleanup(func() {
		cleanupCtx, cancelClean := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelClean()
		_ = dbClient.ExecAsSystem(cleanupCtx, func(tx pgx.Tx) error {
			_, _ = tx.Exec(cleanupCtx, `DELETE FROM public.workspaces WHERE id = $1`, wsID)
			return nil
		})
	})

	if err := dbClient.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, slug, name, status) VALUES ($1,$2,$3,'ACTIVE')`,
			wsID, "e2e-live-"+wsID.String()[:8], "Live E2E Workspace"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.users (uuid, email, password, role, status, organization_id, "createdAt", "updatedAt") VALUES ($1,$2,'hash','owner','active',$3,now(),now())`,
			userID, email, wsID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed workspace/user: %v", err)
	}
	if err := dbClient.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.account_profiles (id, workspace_id, email, display_name, role, created_at, updated_at) VALUES ($1,$2,$3,'E2E Owner','OWNER',now(),now())`,
			userID, wsID, email)
		return err
	}); err != nil {
		t.Fatalf("seed account_profile: %v", err)
	}

	const jwtSecret = "live-e2e-jwt-secret-key-at-least-32-chars!"
	t.Setenv("SCANDRIX_MCP_SERVER_ENABLED", "true")
	authSvc := auth.NewAuthenticator(jwtSecret)
	eval, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}
	router := api.BuildRouter(api.RouterConfig{
		Repo:         repo,
		AuthService:  authSvc,
		StreamHub:    review.NewStreamHub(),
		Evaluator:    eval,
		OAuthService: oauth.NewOAuthService(oauth.ProviderConfig{}, oauth.ProviderConfig{}),
		Mailer:       mailer.NewNoopSender(),
		JWTSecret:    jwtSecret,
		AppBaseURL:   "https://app.scandrix.dev",
	})

	srv := httptest.NewServer(router)
	defer srv.Close()

	// Build real scandrix CLI binary cleanly into TempDir
	tmpDir := t.TempDir()
	cliBin := filepath.Join(tmpDir, "scandrix")
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", cliBin, ".")
	buildCmd.Dir = filepath.Join("..", "..", "cmd", "scandrix")
	if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
		t.Fatalf("build cmd/scandrix: %v\n%s", bErr, string(out))
	}

	ownerJWT, err := authSvc.GenerateTokenWithEmail(userID, wsID, models.RoleOwner, email)
	if err != nil {
		t.Fatalf("GenerateTokenWithEmail: %v", err)
	}

	doJSON := func(method, path, bearer string, body any, extraHdrs ...[2]string) (*http.Response, []byte) {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, rErr := http.NewRequestWithContext(ctx, method, srv.URL+path, rdr)
		if rErr != nil {
			t.Fatalf("new req: %v", rErr)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for _, kv := range extraHdrs {
			req.Header.Set(kv[0], kv[1])
		}
		resp, dErr := srv.Client().Do(req)
		if dErr != nil {
			t.Fatalf("%s %s failed: %v", method, path, dErr)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}

	// 1. Live PKCE Ide Auth (Authorize -> Exchange)
	verifier := "live_e2e_verifier_abcdefghijklmnopqrstuvwxyz0123456"
	vSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(vSum[:])
	rAuth, bAuth := doJSON(http.MethodPost, "/v1/auth/ide/authorize", ownerJWT, map[string]any{
		"redirect_uri":          "http://127.0.0.1:51234/callback",
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"state":                 "st-e2e-1",
	})
	if rAuth.StatusCode >= 300 {
		t.Fatalf("PKCE authorize failed %d: %s", rAuth.StatusCode, string(bAuth))
	}
	var authOut struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(bAuth, &authOut)
	if authOut.Code == "" {
		t.Fatalf("missing PKCE code: %s", string(bAuth))
	}
	rEx, bEx := doJSON(http.MethodPost, "/v1/auth/ide/exchange", "", map[string]any{
		"code":          authOut.Code,
		"code_verifier": verifier,
		"redirect_uri":  "http://127.0.0.1:51234/callback",
	})
	if rEx.StatusCode != http.StatusOK {
		t.Fatalf("PKCE exchange failed %d: %s", rEx.StatusCode, string(bEx))
	}
	var exOut struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(bEx, &exOut)
	if exOut.AccessToken == "" {
		t.Fatalf("missing access_token after exchange: %s", string(bEx))
	}

	// 2. ChatOps Binding + Channel Gate + Skill Publish + CLI `scandrix skills install`
	rBind, bBind := doJSON(http.MethodPut, "/api/v1/chatops/bindings", exOut.AccessToken, map[string]any{
		"provider":         "discord",
		"team_or_guild_id": "guild-" + wsID.String()[:8],
		"display_name":     "E2E Discord",
	})
	if rBind.StatusCode != http.StatusOK {
		t.Fatalf("chatops binding failed %d: %s", rBind.StatusCode, string(bBind))
	}
	rSk, bSk := doJSON(http.MethodPost, "/api/v1/chatops/skills", exOut.AccessToken, map[string]any{
		"slug":             "e2e-safe-sql",
		"name":             "E2E Safe SQL",
		"visibility_scope": "public",
		"skill_markdown":   "# Safe SQL\nUse parameterized pgx queries only.",
	})
	if rSk.StatusCode != http.StatusOK {
		t.Fatalf("chatops skill publish failed %d: %s", rSk.StatusCode, string(bSk))
	}
	skillsOutDir := filepath.Join(tmpDir, "skills")
	skCmd := exec.CommandContext(ctx, cliBin, "skills", "install", "e2e-safe-sql", "--api-url", srv.URL, "--token", exOut.AccessToken, "--dir", skillsOutDir)
	if out, sErr := skCmd.CombinedOutput(); sErr != nil {
		t.Fatalf("scandrix skills install failed: %v\n%s", sErr, string(out))
	}
	installedMD, rErr := os.ReadFile(filepath.Join(skillsOutDir, "e2e-safe-sql", "SKILL.md"))
	if rErr != nil || !strings.Contains(string(installedMD), "parameterized pgx") {
		t.Fatalf("installed SKILL.md invalid: %v content=%q", rErr, string(installedMD))
	}

	// 3. Reverse Tunnel Provision + Real `scandrix tunnel connect` Subprocess + Proxy + Revoke
	internalApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Corp-Backend", "ghes-e2e")
		_, _ = fmt.Fprintf(w, `{"ok":true,"path":%q,"q":%q}`, r.URL.Path, r.URL.RawQuery)
	}))
	defer internalApp.Close()

	rTun, bTun := doJSON(http.MethodPost, "/api/v1/tunnel/agents", exOut.AccessToken, map[string]any{
		"name":            "e2e-corp-ghes",
		"target_provider": "github_enterprise",
		"target_base_url": internalApp.URL,
	})
	if rTun.StatusCode != http.StatusCreated {
		t.Fatalf("tunnel provision failed %d: %s", rTun.StatusCode, string(bTun))
	}
	var tunOut struct {
		Agent struct {
			ID string `json:"id"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(bTun, &tunOut)
	wsConnURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/tunnel/connect"
	tunCtx, cancelTun := context.WithCancel(ctx)
	defer cancelTun()
	tunCmd := exec.CommandContext(tunCtx, cliBin, "tunnel", "connect", "--ws-url", wsConnURL, "--target-url", internalApp.URL, "--token", tunOut.Token, "--reconnect=false")
	if err := tunCmd.Start(); err != nil {
		t.Fatalf("start scandrix tunnel connect: %v", err)
	}
	defer func() {
		cancelTun()
		_ = tunCmd.Wait()
	}()

	var proxiedOK bool
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rPx, bPx := doJSON(http.MethodPost, "/api/v1/tunnel/agents/"+tunOut.Agent.ID+"/proxy", exOut.AccessToken, map[string]any{
			"method": "GET",
			"path":   "/api/v3/repos?per_page=10",
		})
		if rPx.StatusCode == http.StatusOK {
			var pxResp struct {
				Status  int               `json:"status"`
				Headers map[string]string `json:"headers"`
				Body    string            `json:"body"`
			}
			if json.Unmarshal(bPx, &pxResp) == nil && pxResp.Status == http.StatusOK &&
				strings.Contains(pxResp.Body, "per_page=10") &&
				pxResp.Headers["X-Corp-Backend"] == "ghes-e2e" {
				proxiedOK = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !proxiedOK {
		t.Fatalf("live CLI reverse tunnel proxy never succeeded")
	}
	rRev, _ := doJSON(http.MethodDelete, "/api/v1/tunnel/agents/"+tunOut.Agent.ID, exOut.AccessToken, nil)
	if rRev.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 revoking tunnel agent, got %d", rRev.StatusCode)
	}

	// 4. OLAP (AGENTS.md §2.7 null+unavailable), Scheduled Reports + Adhoc CSV + Idempotency-Key
	rOlap, bOlap := doJSON(http.MethodGet, "/api/v1/reports/olap?window_days=30", exOut.AccessToken, nil)
	if rOlap.StatusCode != http.StatusOK || !strings.Contains(string(bOlap), `"single_parent_prs":null`) || !strings.Contains(string(bOlap), `"no_data_source"`) {
		t.Fatalf("OLAP response violated §2.7 contract: %d %s", rOlap.StatusCode, string(bOlap))
	}
	idemKey := "e2e-rep-" + uuid.NewString()
	repPayload := map[string]any{
		"title":         "Monthly E2E",
		"nl_prompt":     "Group PRs by author and priority last 30 days",
		"cron_expr":     "0 9 * * *",
		"timezone":      "UTC",
		"month_end_day": 31,
		"enabled":       true,
	}
	rRep1, bRep1 := doJSON(http.MethodPost, "/v1/reports/", exOut.AccessToken, repPayload, [2]string{"Idempotency-Key", idemKey})
	if rRep1.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/reports/ failed %d: %s", rRep1.StatusCode, string(bRep1))
	}
	rRep2, _ := doJSON(http.MethodPost, "/v1/reports/", exOut.AccessToken, repPayload, [2]string{"Idempotency-Key", idemKey})
	if rRep2.StatusCode != http.StatusOK || rRep2.Header.Get("X-Idempotent-Replayed") != "true" {
		t.Fatalf("expected X-Idempotent-Replayed=true on /v1/reports/, got code=%d hdr=%q", rRep2.StatusCode, rRep2.Header.Get("X-Idempotent-Replayed"))
	}
	rAdhoc, bAdhoc := doJSON(http.MethodPost, "/api/v1/reports/run-adhoc", exOut.AccessToken, map[string]any{"nl_prompt": "Group PRs by priority", "window_days": 30})
	if rAdhoc.StatusCode != http.StatusOK || !strings.Contains(string(bAdhoc), `"csv"`) {
		t.Fatalf("adhoc report failed %d: %s", rAdhoc.StatusCode, string(bAdhoc))
	}

	// 5. Hosted MCP OAuth Discovery + DCR + Authorize + Token Exchange + Scoped /mcp Enforcement
	rDisc, bDisc := doJSON(http.MethodGet, "/.well-known/oauth-authorization-server", "", nil)
	if rDisc.StatusCode != http.StatusOK || !strings.Contains(string(bDisc), `"S256"`) {
		t.Fatalf("MCP discovery failed %d: %s", rDisc.StatusCode, string(bDisc))
	}
	rDCR, bDCR := doJSON(http.MethodPost, "/api/v1/mcp/oauth/register", exOut.AccessToken, map[string]any{
		"client_name":   "Cursor E2E",
		"redirect_uris": []string{"http://127.0.0.1:51999/cb"},
		"scope":         "triage:read",
	})
	if rDCR.StatusCode != http.StatusCreated {
		t.Fatalf("MCP DCR failed %d: %s", rDCR.StatusCode, string(bDCR))
	}
	var dcrOut struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(bDCR, &dcrOut)

	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	authzURL := fmt.Sprintf("%s/api/v1/mcp/oauth/authorize?client_id=%s&redirect_uri=%s&code_challenge=%s&code_challenge_method=S256&scope=triage:read&state=st1",
		srv.URL, url.QueryEscape(dcrOut.ClientID), url.QueryEscape("http://127.0.0.1:51999/cb"), url.QueryEscape(challenge))
	reqCons, _ := http.NewRequestWithContext(ctx, http.MethodPost, authzURL, nil)
	reqCons.Header.Set("Authorization", "Bearer "+exOut.AccessToken)
	reqCons.Header.Set("Origin", srv.URL)
	respCons, cErr := noRedirectClient.Do(reqCons)
	if cErr != nil || respCons.StatusCode != http.StatusFound {
		t.Fatalf("MCP consent failed err=%v code=%v", cErr, respCons)
	}
	respCons.Body.Close()
	loc, _ := url.Parse(respCons.Header.Get("Location"))
	mcpCode := loc.Query().Get("code")
	rTok, bTok := doJSON(http.MethodPost, "/mcp/oauth/token", "", map[string]any{
		"code":          mcpCode,
		"code_verifier": verifier,
		"redirect_uri":  "http://127.0.0.1:51999/cb",
		"client_id":     dcrOut.ClientID,
	})
	if rTok.StatusCode != http.StatusOK {
		t.Fatalf("MCP token failed %d: %s", rTok.StatusCode, string(bTok))
	}
	var mcpTok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(bTok, &mcpTok)

	rMCPRead, bMCPRead := doJSON(http.MethodPost, "/mcp", mcpTok.AccessToken, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "list_triage_prs", "arguments": map[string]any{}},
	})
	if rMCPRead.StatusCode != http.StatusOK {
		t.Fatalf("MCP scoped read failed %d: %s", rMCPRead.StatusCode, string(bMCPRead))
	}
	rMCPWrite, _ := doJSON(http.MethodPost, "/mcp", mcpTok.AccessToken, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "drixy_generate_artifacts", "arguments": map[string]any{"diff": ""}},
	})
	if rMCPWrite.StatusCode != http.StatusForbidden {
		t.Fatalf("MCP narrow triage:read token must be forbidden (403) on write tool, got %d", rMCPWrite.StatusCode)
	}
}
