package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

// OAuthServer implements RFC 7591 Dynamic Client Registration and RFC 7636 PKCE OAuth 2.0
// consent + token exchange for Hosted ScanDrix MCP servers with fail-closed zero-scope defaults.
type OAuthServer struct {
	db        *database.Client
	authSvc   *auth.Authenticator
	issuerURL string
}

// NewOAuthServer constructs the hosted MCP OAuth DCR+PKCE server.
func NewOAuthServer(db *database.Client, authSvc *auth.Authenticator, issuerURL string) *OAuthServer {
	return &OAuthServer{
		db:        db,
		authSvc:   authSvc,
		issuerURL: strings.TrimRight(issuerURL, "/"),
	}
}

// HandleRegister implements RFC 7591 Dynamic Client Registration (POST /mcp/oauth/register).
func (o *OAuthServer) HandleRegister(w http.ResponseWriter, r *http.Request) {
	if o == nil || o.db == nil {
		http.Error(w, `{"error":"oauth storage unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"authenticated workspace required for DCR registration"}`, http.StatusUnauthorized)
		return
	}
	var body struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		Scope        string   `json:"scope"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.ClientName) == "" || len(body.RedirectURIs) == 0 {
		http.Error(w, `{"error":"client_name and redirect_uris are required"}`, http.StatusBadRequest)
		return
	}
	for _, ru := range body.RedirectURIs {
		u, uErr := url.Parse(strings.TrimSpace(ru))
		isLoopbackHTTP := u != nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost")
		if uErr != nil || (u.Scheme != "https" && !isLoopbackHTTP) {
			http.Error(w, `{"error":"redirect_uri must use https or loopback http://127.0.0.1"}`, http.StatusBadRequest)
			return
		}
	}

	// Zero-scope fail-closed default unless explicitly allow-listed scopes are requested.
	scopes := filterAllowedMCPScopes(strings.Fields(body.Scope))
	clientID := "mcp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]

	if err := o.db.ExecWithTenant(r.Context(), wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(r.Context(), `
			INSERT INTO public.mcp_oauth_clients (workspace_id, client_id, client_name, redirect_uris, allowed_scopes)
			VALUES ($1,$2,$3,$4,$5)
		`, wsID, clientID, strings.TrimSpace(body.ClientName), body.RedirectURIs, scopes)
		return err
	}); err != nil {
		http.Error(w, `{"error":"failed registering OAuth client"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"client_id":     clientID,
		"client_name":   body.ClientName,
		"redirect_uris": body.RedirectURIs,
		"scope":         strings.Join(scopes, " "),
	})
}

// HandleAuthorizeConsent renders an HTML consent view (GET) or approves an S256 PKCE authorization code (POST).
func (o *OAuthServer) HandleAuthorizeConsent(w http.ResponseWriter, r *http.Request) {
	if o == nil || o.db == nil {
		http.Error(w, `{"error":"oauth storage unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	wsID, err := auth.WorkspaceFromContext(r.Context())
	profile, profErr := auth.AccountProfileFromContext(r.Context())
	if err != nil || !profErr || wsID == uuid.Nil || profile == nil {
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}

	clientID := strings.TrimSpace(r.URL.Query().Get("client_id"))
	redirectURI := strings.TrimSpace(r.URL.Query().Get("redirect_uri"))
	challenge := strings.TrimSpace(r.URL.Query().Get("code_challenge"))
	method := strings.TrimSpace(r.URL.Query().Get("code_challenge_method"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	reqScopes := filterAllowedMCPScopes(strings.Fields(r.URL.Query().Get("scope")))

	if method != "S256" || challenge == "" || clientID == "" || redirectURI == "" {
		http.Error(w, `{"error":"client_id, redirect_uri, and S256 code_challenge are required"}`, http.StatusBadRequest)
		return
	}

	var clientName string
	var registeredURIs []string
	var allowedClientScopes []string
	if qErr := o.db.ExecWithTenant(r.Context(), wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), `
			SELECT client_name, redirect_uris, allowed_scopes FROM public.mcp_oauth_clients
			WHERE workspace_id = $1 AND client_id = $2
		`, wsID, clientID).Scan(&clientName, &registeredURIs, &allowedClientScopes)
	}); qErr != nil {
		http.Error(w, `{"error":"unknown MCP OAuth client"}`, http.StatusBadRequest)
		return
	}
	if len(allowedClientScopes) > 0 {
		allowMap := make(map[string]bool, len(allowedClientScopes))
		for _, s := range allowedClientScopes {
			allowMap[s] = true
		}
		var constrained []string
		for _, s := range reqScopes {
			if allowMap[s] {
				constrained = append(constrained, s)
			}
		}
		reqScopes = constrained
	}
	uriMatched := false
	for _, allowed := range registeredURIs {
		if allowed == redirectURI {
			uriMatched = true
			break
		}
	}
	if !uriMatched {
		http.Error(w, `{"error":"redirect_uri mismatch"}`, http.StatusBadRequest)
		return
	}

	if r.Method == http.MethodGet {
		parsedRedirect, _ := url.Parse(redirectURI)
		hostLabel := "application"
		if parsedRedirect != nil && parsedRedirect.Hostname() != "" {
			hostLabel = parsedRedirect.Hostname()
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><html><body><h2>Authorize " + html.EscapeString(clientName) + "</h2>" +
			"<p>Workspace: " + html.EscapeString(wsID.String()) + "</p>" +
			"<p>Requested Scopes: " + html.EscapeString(strings.Join(reqScopes, ", ")) + "</p>" +
			"<form method='POST'><button type='submit'>Approve &amp; Return to " + html.EscapeString(hostLabel) + "</button></form>" +
			"</body></html>"))
		return
	}

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if r.Host != "" {
		if origin == "" {
			if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") {
				http.Error(w, `{"error":"CSRF origin header required"}`, http.StatusForbidden)
				return
			}
		} else if uo, uErr := url.Parse(origin); uErr != nil || !strings.EqualFold(uo.Host, r.Host) {
			http.Error(w, `{"error":"CSRF origin mismatch"}`, http.StatusForbidden)
			return
		}
	}

	// Zero-scope fail-closed default when user/client did not approve any valid scope.
	if len(reqScopes) == 0 {
		http.Error(w, `{"error":"at least one valid MCP scope must be granted"}`, http.StatusForbidden)
		return
	}

	rawBuf := make([]byte, 24)
	if _, err := rand.Read(rawBuf); err != nil {
		http.Error(w, `{"error":"failed generating authorization code"}`, http.StatusInternalServerError)
		return
	}
	code := base64.RawURLEncoding.EncodeToString(rawBuf)
	sum := sha256.Sum256([]byte(code))
	codeHash := hex.EncodeToString(sum[:])

	if err := o.db.ExecWithTenant(r.Context(), wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(r.Context(), `
			INSERT INTO public.mcp_oauth_codes (
				code_hash, workspace_id, client_id, user_id, redirect_uri, code_challenge, code_challenge_method, granted_scopes, expires_at
			) VALUES ($1,$2,$3,$4,$5,$6,'S256',$7,$8)
		`, codeHash, wsID, clientID, profile.ID, redirectURI, challenge, reqScopes, time.Now().UTC().Add(5*time.Minute))
		return err
	}); err != nil {
		http.Error(w, `{"error":"failed saving authorization code"}`, http.StatusInternalServerError)
		return
	}

	normalizedRedirectURI := strings.ReplaceAll(redirectURI, "\\", "/")
	target, err := url.Parse(normalizedRedirectURI)
	if err != nil {
		http.Error(w, `{"error":"invalid redirect_uri"}`, http.StatusBadRequest)
		return
	}
	switch strings.ToLower(target.Scheme) {
	case "javascript", "data", "file", "vbscript":
		http.Error(w, `{"error":"invalid redirect_uri scheme"}`, http.StatusBadRequest)
		return
	case "":
		// Relative or protocol-relative URIs are never valid OAuth redirect targets.
		http.Error(w, `{"error":"invalid redirect_uri scheme"}`, http.StatusBadRequest)
		return
	}
	q := target.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// HandleToken verifies PKCE S256 code_verifier, enforces single-use code consumption, and issues a workspace-locked JWT.
func (o *OAuthServer) HandleToken(w http.ResponseWriter, r *http.Request) {
	if o == nil || o.db == nil || o.authSvc == nil {
		http.Error(w, `{"error":"oauth service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	var code, verifier, redirectURI, clientID string
	if strings.Contains(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		_ = r.ParseForm()
		code = r.FormValue("code")
		verifier = r.FormValue("code_verifier")
		redirectURI = r.FormValue("redirect_uri")
		clientID = r.FormValue("client_id")
	} else {
		var body map[string]string
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body)
		code = body["code"]
		verifier = body["code_verifier"]
		redirectURI = body["redirect_uri"]
		clientID = body["client_id"]
	}
	if code == "" || verifier == "" || redirectURI == "" {
		http.Error(w, `{"error":"code, code_verifier, and redirect_uri required"}`, http.StatusBadRequest)
		return
	}
	sum := sha256.Sum256([]byte(code))
	codeHash := hex.EncodeToString(sum[:])

	var wsID, userID uuid.UUID
	var dbClientID, dbRedirect, challenge string
	var scopes []string
	err := o.db.ExecAsSystem(r.Context(), func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), `
			UPDATE public.mcp_oauth_codes
			SET used_at = now()
			WHERE code_hash = $1 AND used_at IS NULL AND expires_at > now()
			RETURNING workspace_id, client_id, user_id, redirect_uri, code_challenge, granted_scopes
		`, codeHash).Scan(&wsID, &dbClientID, &userID, &dbRedirect, &challenge, &scopes)
	})
	if err != nil {
		http.Error(w, `{"error":"invalid or expired authorization code"}`, http.StatusBadRequest)
		return
	}
	if (clientID != "" && clientID != dbClientID) || redirectURI != dbRedirect {
		http.Error(w, `{"error":"client or redirect_uri mismatch"}`, http.StatusBadRequest)
		return
	}
	vSum := sha256.Sum256([]byte(verifier))
	computedChallenge := base64.RawURLEncoding.EncodeToString(vSum[:])
	if computedChallenge != challenge {
		http.Error(w, `{"error":"PKCE code_verifier mismatch"}`, http.StatusUnauthorized)
		return
	}
	if len(scopes) == 0 {
		http.Error(w, `{"error":"zero granted scopes"}`, http.StatusForbidden)
		return
	}

	// Look up the user's real role inside the target workspace instead of trusting a hardcoded constant.
	resolvedRole := models.RoleViewer
	_ = o.db.ExecWithTenant(r.Context(), wsID, func(tx pgx.Tx) error {
		var rawRole string
		if qErr := tx.QueryRow(r.Context(), `
			SELECT role FROM public.account_profiles
			WHERE id = $1 AND workspace_id = $2
			LIMIT 1
		`, userID, wsID).Scan(&rawRole); qErr == nil && rawRole != "" {
			resolvedRole = models.UserRole(rawRole)
		}
		return nil
	})

	tok, err := o.authSvc.GenerateTokenWithScopes(userID, wsID, resolvedRole, "", scopes)
	if err != nil {
		http.Error(w, `{"error":"failed minting MCP access token"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": tok,
		"token_type":   "Bearer",
		"expires_in":   int64(o.authSvc.AccessTokenTTL().Seconds()),
		"scope":        strings.Join(scopes, " "),
		"workspace_id": wsID.String(),
	})
}

// HandleAuthorizationServerMetadata implements RFC 8414 OAuth 2.0 Authorization Server discovery
// so standard hosted MCP clients can discover authorization, token, and DCR endpoints.
func (o *OAuthServer) HandleAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	base := o.issuerURL
	if base == "" && r.Host != "" {
		scheme := "https"
		if strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost") {
			scheme = "http"
		}
		base = scheme + "://" + r.Host
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/mcp/oauth/authorize",
		"token_endpoint":                        base + "/mcp/oauth/token",
		"registration_endpoint":                 base + "/mcp/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported": []string{
			"mcp:read", "mcp:write", "triage:read", "explain:read",
			"verify:read", "reports:read", "plans:read", "security:read", "security:write",
		},
	})
}

func filterAllowedMCPScopes(in []string) []string {
	allowed := map[string]bool{
		"mcp:read":       true,
		"mcp:write":      true,
		"triage:read":    true,
		"explain:read":   true,
		"verify:read":    true,
		"reports:read":   true,
		"plans:read":     true,
		"security:read":  true,
		"security:write": true,
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		if allowed[s] && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
