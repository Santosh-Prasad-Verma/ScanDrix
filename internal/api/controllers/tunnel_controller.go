package controllers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/tunnel"
	"golang.org/x/net/websocket"
)

// TunnelController exposes Reverse Tunnel Gateway provisioning, status, WSS ingress, and HTTP proxy endpoints.
type TunnelController struct {
	gw *tunnel.Gateway
}

// NewTunnelController constructs the Reverse Tunnel REST + WebSocket controller.
func NewTunnelController(repo *database.Repository) *TunnelController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &TunnelController{
		gw: tunnel.NewGateway(dbc),
	}
}

// WithRedis attaches Redis Pub/Sub cross-pod WebSocket forwarding to the reverse tunnel gateway.
func (c *TunnelController) WithRedis(rdb *redis.Client) *TunnelController {
	if c != nil && c.gw != nil && rdb != nil {
		c.gw.SetRedisClient(rdb)
	}
	return c
}

// ProtectedRoutes mounts RBAC-guarded tunnel agent administration & proxy routes.
func (c *TunnelController) ProtectedRoutes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, res rbac.Resource, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, res)(fn)
	}

	r.Method(http.MethodGet, "/agents", wrap(rbac.ActionRead, rbac.ResourceIntegrations, c.handleListAgents))
	r.Method(http.MethodPost, "/agents", wrap(rbac.ActionManage, rbac.ResourceIntegrations, c.handleProvisionAgent))
	r.Method(http.MethodPost, "/agents/{agentId}/proxy", wrap(rbac.ActionUpdate, rbac.ResourceIntegrations, c.handleProxyRequest))
	r.Method(http.MethodPost, "/agents/{agentId}/revoke", wrap(rbac.ActionManage, rbac.ResourceIntegrations, c.handleRevokeAgent))
	r.Method(http.MethodDelete, "/agents/{agentId}", wrap(rbac.ActionManage, rbac.ResourceIntegrations, c.handleRevokeAgent))
	return r
}

// HandleWebSocketConnect authenticates inbound outbound-WSS tunnel connectors via Bearer token and serves frames.
func (c *TunnelController) HandleWebSocketConnect(w http.ResponseWriter, r *http.Request) {
	if c.gw == nil {
		http.Error(w, "tunnel gateway unavailable", http.StatusServiceUnavailable)
		return
	}
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	tok := strings.TrimPrefix(authHdr, "Bearer ")
	if tok == authHdr || tok == "" {
		http.Error(w, "Bearer tunnel token required", http.StatusUnauthorized)
		return
	}
	agent, err := c.gw.AuthenticateToken(r.Context(), tok)
	if err != nil || agent == nil {
		http.Error(w, "invalid tunnel connector token", http.StatusUnauthorized)
		return
	}
	websocket.Server{
		Handler: func(ws *websocket.Conn) {
			c.gw.RegisterAndServeWS(r.Context(), agent.WorkspaceID, agent.ID, ws)
		},
	}.ServeHTTP(w, r)
}

func (c *TunnelController) handleListAgents(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	agents, err := c.gw.ListAgents(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing tunnel agents", err)
		return
	}
	if agents == nil {
		agents = []tunnel.TunnelAgent{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (c *TunnelController) handleProvisionAgent(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	var body struct {
		Name           string `json:"name"`
		TargetProvider string `json:"target_provider"`
		TargetBaseURL  string `json:"target_base_url"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	if body.TargetProvider == "" {
		body.TargetProvider = "custom"
	}
	agent, rawToken, err := c.gw.ProvisionAgent(r.Context(), wsID, profile.ID, body.Name, body.TargetProvider, body.TargetBaseURL)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusCreated, map[string]any{
		"agent": agent,
		"token": rawToken, // Displayed once at provision time
	})
}

func (c *TunnelController) handleProxyRequest(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	agentID, err := uuid.Parse(chi.URLParam(r, "agentId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid agentId", err)
		return
	}
	var body struct {
		Method  string            `json:"method"`
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if !decodeBoundedJSON(w, r, &body, 1<<20) {
		return
	}
	if body.Method == "" {
		body.Method = http.MethodGet
	}
	resp, err := c.gw.ProxyRequest(r.Context(), wsID, agentID, body.Method, body.Path, body.Headers, []byte(body.Body))
	if err != nil {
		if errors.Is(err, tunnel.ErrForbiddenAgent) {
			writeJSONError(w, r, http.StatusForbidden, err.Error(), err)
			return
		}
		writeJSONError(w, r, http.StatusBadGateway, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"status":  resp.Status,
		"headers": resp.Headers,
		"body":    string(resp.Body),
		"error":   resp.Error,
	})
}

func (c *TunnelController) handleRevokeAgent(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	agentID, err := uuid.Parse(chi.URLParam(r, "agentId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid agentId", err)
		return
	}
	if err := c.gw.RevokeAgent(r.Context(), wsID, agentID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "tunnel agent not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed revoking tunnel agent", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"revoked": true, "agent_id": agentID})
}
