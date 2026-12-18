package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/database"
	"golang.org/x/net/websocket"
)

// TunnelAgent mirrors public.tunnel_agents.
type TunnelAgent struct {
	ID              uuid.UUID  `json:"id"`
	WorkspaceID     uuid.UUID  `json:"workspace_id"`
	Name            string     `json:"name"`
	TargetProvider  string     `json:"target_provider"`
	TargetBaseURL   string     `json:"target_base_url"`
	Status          string     `json:"status"`
	LastHeartbeatAt *time.Time `json:"last_heartbeat_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// TunnelFrame is multiplexed across the persistent outbound WSS Reverse Tunnel.
type TunnelFrame struct {
	Type      string            `json:"type"` // req | resp | ping
	RequestID string            `json:"req_id,omitempty"`
	Method    string            `json:"method,omitempty"`
	Path      string            `json:"path,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Body      []byte            `json:"body,omitempty"`
	Status    int               `json:"status,omitempty"`
	Error     string            `json:"error,omitempty"`
}

type tunnelSession struct {
	agentID     uuid.UUID
	workspaceID uuid.UUID
	ws          *websocket.Conn
	sendMu      sync.Mutex
	waitMu      sync.Mutex
	waiters     map[string]chan TunnelFrame
}

// Gateway manages air-walled outbound WebSocket connectors for private GHES/GitLab/Bitbucket/MCP servers.
type Gateway struct {
	db       *database.Client
	rdb      *redis.Client
	mu       sync.RWMutex
	sessions map[uuid.UUID]*tunnelSession
}

type tunnelRelayEnvelope struct {
	WorkspaceID  uuid.UUID   `json:"workspace_id"`
	ReplyChannel string      `json:"reply_channel"`
	Frame        TunnelFrame `json:"frame"`
}

func tunnelReqChannel(agentID uuid.UUID) string {
	return "scandrix:tunnel:req:" + agentID.String()
}

func tunnelRespChannel(reqID string) string {
	return "scandrix:tunnel:resp:" + reqID
}

// SetRedisClient attaches a Redis client so ProxyRequest forwards across API/worker pods over Pub/Sub.
func (g *Gateway) SetRedisClient(rdb *redis.Client) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.rdb = rdb
	g.mu.Unlock()
}

func normalizeTunnelProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "github_enterprise", "ghes":
		return "github_enterprise"
	case "gitlab_self_managed", "gitlab":
		return "gitlab_self_managed"
	case "bitbucket_datacenter", "bitbucket":
		return "bitbucket_datacenter"
	case "mcp_private", "mcp":
		return "mcp_private"
	default:
		return "custom"
	}
}

// NewGateway constructs a Reverse Tunnel Gateway bound cleanly to PostgreSQL.
func NewGateway(db *database.Client) *Gateway {
	return &Gateway{
		db:       db,
		sessions: make(map[uuid.UUID]*tunnelSession),
	}
}

// ProvisionAgent creates a tunnel_agents row with a freshly generated bearer token whose SHA-256
// hash alone is persisted cleanly in PostgreSQL.
func (g *Gateway) ProvisionAgent(ctx context.Context, wsID, actorID uuid.UUID, name, provider, targetBaseURL string) (agent *TunnelAgent, rawToken string, err error) {
	if g == nil || g.db == nil {
		return nil, "", errors.New("tunnel database unavailable")
	}
	u, uErr := url.Parse(strings.TrimSpace(targetBaseURL))
	if uErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", errors.New("valid http/https target_base_url required")
	}
	provider = normalizeTunnelProvider(provider)
	tokBytes := make([]byte, 24)
	if _, err := rand.Read(tokBytes); err != nil {
		return nil, "", err
	}
	rawToken = "sdxtun_" + hex.EncodeToString(tokBytes)
	sum := sha256.Sum256([]byte(rawToken))
	tokHash := hex.EncodeToString(sum[:])

	var out TunnelAgent
	err = g.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.tunnel_agents (
				id, workspace_id, name, target_provider, target_base_url, token_hash, status, created_by
			) VALUES ($1,$2,$3,$4,$5,$6,'offline',$7)
			RETURNING id, workspace_id, name, target_provider, target_base_url, status, last_heartbeat_at, created_at
		`, uuid.New(), wsID, strings.TrimSpace(name), provider, strings.TrimRight(targetBaseURL, "/"), tokHash, actorID).
			Scan(&out.ID, &out.WorkspaceID, &out.Name, &out.TargetProvider, &out.TargetBaseURL, &out.Status, &out.LastHeartbeatAt, &out.CreatedAt)
	})
	if err != nil {
		return nil, "", err
	}
	return &out, rawToken, nil
}

// ListAgents returns configured reverse tunnel agents inside workspace tenant scope.
func (g *Gateway) ListAgents(ctx context.Context, wsID uuid.UUID) ([]TunnelAgent, error) {
	if g == nil || g.db == nil {
		return nil, errors.New("tunnel database unavailable")
	}
	var out []TunnelAgent
	err := g.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, name, target_provider, target_base_url, status, last_heartbeat_at, created_at
			FROM public.tunnel_agents
			WHERE workspace_id = $1
			ORDER BY created_at DESC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a TunnelAgent
			if err := rows.Scan(&a.ID, &a.WorkspaceID, &a.Name, &a.TargetProvider, &a.TargetBaseURL, &a.Status, &a.LastHeartbeatAt, &a.CreatedAt); err != nil {
				return err
			}
			a.Status = g.effectiveStatus(a.ID, a.Status)
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// AuthenticateToken verifies a tunnel connector bearer token against token_hash via ExecAsSystem.
func (g *Gateway) AuthenticateToken(ctx context.Context, rawToken string) (*TunnelAgent, error) {
	if g == nil || g.db == nil || strings.TrimSpace(rawToken) == "" {
		return nil, errors.New("invalid tunnel token")
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))
	tokHash := hex.EncodeToString(sum[:])

	var a TunnelAgent
	err := g.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			UPDATE public.tunnel_agents
			SET status = 'online', last_heartbeat_at = now()
			WHERE token_hash = $1 AND status <> 'revoked'
			RETURNING id, workspace_id, name, target_provider, target_base_url, status, last_heartbeat_at, created_at
		`, tokHash).Scan(&a.ID, &a.WorkspaceID, &a.Name, &a.TargetProvider, &a.TargetBaseURL, &a.Status, &a.LastHeartbeatAt, &a.CreatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// RevokeAgent marks a workspace tunnel agent as revoked in PostgreSQL and terminates any active WebSocket session.
func (g *Gateway) RevokeAgent(ctx context.Context, wsID, agentID uuid.UUID) error {
	if g == nil {
		return errors.New("tunnel gateway unavailable")
	}
	if g.db != nil {
		var rows int64
		err := g.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			tag, e := tx.Exec(ctx, `
				UPDATE public.tunnel_agents
				SET status = 'revoked', last_heartbeat_at = last_heartbeat_at
				WHERE workspace_id = $1 AND id = $2
			`, wsID, agentID)
			rows = tag.RowsAffected()
			return e
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return pgx.ErrNoRows
		}
	}
	return g.RevokeLocalSession(wsID, agentID)
}

func (g *Gateway) RevokeLocalSession(wsID, agentID uuid.UUID) error {
	g.mu.Lock()
	sess := g.sessions[agentID]
	if sess != nil && (wsID == uuid.Nil || sess.workspaceID == wsID) {
		delete(g.sessions, agentID)
		if sess.ws != nil {
			_ = sess.ws.Close()
		}
	}
	g.mu.Unlock()
	return nil
}

func (g *Gateway) effectiveStatus(agentID uuid.UUID, dbStatus string) string {
	g.mu.RLock()
	_, live := g.sessions[agentID]
	rdb := g.rdb
	g.mu.RUnlock()
	if live {
		return "online"
	}
	if dbStatus == "revoked" {
		return "revoked"
	}
	if rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		counts, err := rdb.PubSubNumSub(ctx, tunnelReqChannel(agentID)).Result()
		cancel()
		if err == nil && counts[tunnelReqChannel(agentID)] > 0 {
			return "online"
		}
	}
	return "offline"
}

// RegisterAndServeWS binds a connected agent WebSocket session and pumps response frames until disconnect.
func (g *Gateway) RegisterAndServeWS(ctx context.Context, wsID, agentID uuid.UUID, ws *websocket.Conn) {
	if ws != nil {
		ws.MaxPayloadBytes = 4 << 20
	}
	sess := &tunnelSession{
		agentID:     agentID,
		workspaceID: wsID,
		ws:          ws,
		waiters:     make(map[string]chan TunnelFrame),
	}
	g.mu.Lock()
	if prev := g.sessions[agentID]; prev != nil && prev.ws != nil {
		_ = prev.ws.Close()
	}
	g.sessions[agentID] = sess
	rdb := g.rdb
	g.mu.Unlock()

	wsCtx, wsCancel := context.WithCancel(ctx)
	var relayDone chan struct{}
	if rdb != nil {
		relayDone = make(chan struct{})
		sub := rdb.Subscribe(wsCtx, tunnelReqChannel(agentID))
		readyCtx, readyCancel := context.WithTimeout(wsCtx, time.Second)
		_, _ = sub.Receive(readyCtx)
		readyCancel()

		go func() {
			defer close(relayDone)
			defer func() { _ = sub.Close() }()
			ch := sub.Channel()
			for {
				select {
				case <-wsCtx.Done():
					return
				case msg, ok := <-ch:
					if !ok {
						return
					}
					var env tunnelRelayEnvelope
					if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil || env.ReplyChannel == "" {
						continue
					}
					go g.handleRelayedRequest(wsCtx, rdb, sess, wsID, env)
				}
			}
		}()
	}

	defer func() {
		wsCancel()
		if relayDone != nil {
			<-relayDone
		}
		g.mu.Lock()
		if g.sessions[agentID] == sess {
			delete(g.sessions, agentID)
		}
		g.mu.Unlock()
		if g.db != nil {
			_ = g.db.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
				_, _ = tx.Exec(context.Background(), `UPDATE public.tunnel_agents SET status = 'offline' WHERE id = $1 AND status = 'online'`, agentID)
				return nil
			})
		}
	}()

	for {
		var frame TunnelFrame
		if err := websocket.JSON.Receive(ws, &frame); err != nil {
			return
		}
		if frame.Type == "ping" && g.db != nil {
			_ = g.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
				_, _ = tx.Exec(ctx, `UPDATE public.tunnel_agents SET last_heartbeat_at = now() WHERE id = $1`, agentID)
				return nil
			})
			continue
		}
		if frame.Type == "resp" && frame.RequestID != "" {
			sess.waitMu.Lock()
			ch := sess.waiters[frame.RequestID]
			sess.waitMu.Unlock()
			if ch != nil {
				select {
				case ch <- frame:
				default:
				}
			}
		}
	}
}

var ErrForbiddenAgent = errors.New("tunnel agent does not belong to workspace")

func sanitizeProxyPath(raw string) (string, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		clean = "/"
	}
	parsed, err := url.Parse(clean)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" {
		return "", errors.New("proxy path must be relative without scheme or host")
	}
	if strings.Contains(parsed.Path, "..") {
		return "", errors.New("path traversal not allowed in tunnel proxy request")
	}
	pathPart := "/" + strings.TrimLeft(parsed.Path, "/")
	if parsed.RawQuery != "" {
		return pathPart + "?" + parsed.RawQuery, nil
	}
	return pathPart, nil
}

// ProxyRequest forwards an HTTP call down a live connected reverse tunnel scoped strictly to wsID.
func (g *Gateway) ProxyRequest(ctx context.Context, wsID, agentID uuid.UUID, method, reqPath string, headers map[string]string, body []byte) (TunnelFrame, error) {
	if g.db != nil && wsID != uuid.Nil {
		var ownerWS uuid.UUID
		var status string
		err := g.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT workspace_id, status FROM public.tunnel_agents
				WHERE workspace_id = $1 AND id = $2
			`, wsID, agentID).Scan(&ownerWS, &status)
		})
		if err != nil {
			return TunnelFrame{}, ErrForbiddenAgent
		}
		if status == "revoked" {
			return TunnelFrame{}, errors.New("tunnel agent has been revoked")
		}
	}

	g.mu.RLock()
	sess := g.sessions[agentID]
	rdb := g.rdb
	g.mu.RUnlock()
	if sess == nil {
		if rdb == nil {
			return TunnelFrame{}, errors.New("tunnel agent offline")
		}
		return g.proxyViaRedisRelay(ctx, rdb, wsID, agentID, method, reqPath, headers, body)
	}
	return g.dispatchLocalSession(ctx, sess, wsID, method, reqPath, headers, body)
}

func (g *Gateway) dispatchLocalSession(ctx context.Context, sess *tunnelSession, wsID uuid.UUID, method, reqPath string, headers map[string]string, body []byte) (TunnelFrame, error) {
	if sess == nil {
		return TunnelFrame{}, errors.New("tunnel agent offline")
	}
	if wsID != uuid.Nil && sess.workspaceID != uuid.Nil && sess.workspaceID != wsID {
		return TunnelFrame{}, ErrForbiddenAgent
	}

	safePath, err := sanitizeProxyPath(reqPath)
	if err != nil {
		return TunnelFrame{}, err
	}

	reqID := uuid.NewString()
	ch := make(chan TunnelFrame, 1)
	sess.waitMu.Lock()
	sess.waiters[reqID] = ch
	sess.waitMu.Unlock()
	defer func() {
		sess.waitMu.Lock()
		delete(sess.waiters, reqID)
		sess.waitMu.Unlock()
	}()

	sess.sendMu.Lock()
	err = websocket.JSON.Send(sess.ws, TunnelFrame{
		Type:      "req",
		RequestID: reqID,
		Method:    method,
		Path:      safePath,
		Headers:   headers,
		Body:      body,
	})
	sess.sendMu.Unlock()
	if err != nil {
		return TunnelFrame{}, fmt.Errorf("tunnel send failed: %w", err)
	}

	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return TunnelFrame{}, ctx.Err()
	case <-time.After(30 * time.Second):
		return TunnelFrame{}, errors.New("tunnel proxy timeout")
	}
}

func (g *Gateway) handleRelayedRequest(ctx context.Context, rdb *redis.Client, sess *tunnelSession, wsID uuid.UUID, env tunnelRelayEnvelope) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var resp TunnelFrame
	if wsID != uuid.Nil && env.WorkspaceID != wsID {
		resp = TunnelFrame{Type: "resp", RequestID: env.Frame.RequestID, Status: http.StatusForbidden, Error: ErrForbiddenAgent.Error()}
	} else {
		frame, err := g.dispatchLocalSession(reqCtx, sess, env.WorkspaceID, env.Frame.Method, env.Frame.Path, env.Frame.Headers, env.Frame.Body)
		if err != nil {
			resp = TunnelFrame{Type: "resp", RequestID: env.Frame.RequestID, Status: http.StatusBadGateway, Error: err.Error()}
		} else {
			resp = frame
		}
	}

	if encoded, err := json.Marshal(resp); err == nil {
		pubCtx, pubCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = rdb.Publish(pubCtx, env.ReplyChannel, string(encoded)).Err()
		pubCancel()
	}
}

func (g *Gateway) proxyViaRedisRelay(ctx context.Context, rdb *redis.Client, wsID, agentID uuid.UUID, method, reqPath string, headers map[string]string, body []byte) (TunnelFrame, error) {
	safePath, err := sanitizeProxyPath(reqPath)
	if err != nil {
		return TunnelFrame{}, err
	}
	reqID := uuid.NewString()
	replyCh := tunnelRespChannel(reqID)

	sub := rdb.Subscribe(ctx, replyCh)
	defer func() { _ = sub.Close() }()
	readyCtx, readyCancel := context.WithTimeout(ctx, time.Second)
	if _, err := sub.Receive(readyCtx); err != nil {
		readyCancel()
		return TunnelFrame{}, fmt.Errorf("tunnel relay subscribe failed: %w", err)
	}
	readyCancel()

	env := tunnelRelayEnvelope{
		WorkspaceID:  wsID,
		ReplyChannel: replyCh,
		Frame: TunnelFrame{
			Type:      "req",
			RequestID: reqID,
			Method:    method,
			Path:      safePath,
			Headers:   headers,
			Body:      body,
		},
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		return TunnelFrame{}, err
	}
	receivers, err := rdb.Publish(ctx, tunnelReqChannel(agentID), string(encoded)).Result()
	if err != nil {
		return TunnelFrame{}, fmt.Errorf("tunnel relay publish failed: %w", err)
	}
	if receivers == 0 {
		return TunnelFrame{}, errors.New("tunnel agent offline")
	}

	msgCh := sub.Channel()
	select {
	case msg, ok := <-msgCh:
		if !ok {
			return TunnelFrame{}, errors.New("tunnel relay closed")
		}
		var resp TunnelFrame
		if err := json.Unmarshal([]byte(msg.Payload), &resp); err != nil {
			return TunnelFrame{}, err
		}
		if resp.Error == ErrForbiddenAgent.Error() {
			return TunnelFrame{}, ErrForbiddenAgent
		}
		return resp, nil
	case <-ctx.Done():
		return TunnelFrame{}, ctx.Err()
	case <-time.After(30 * time.Second):
		return TunnelFrame{}, errors.New("tunnel proxy timeout")
	}
}

// ServeConnectorLoop runs the air-walled client side: dials ScanDrix WSS Gateway, sends periodic
// heartbeat pings, and proxies requests exclusively to the configured local targetBaseURL.
func ServeConnectorLoop(ctx context.Context, wsConn *websocket.Conn, targetBaseURL string, httpClient *http.Client) error {
	cleanBase := strings.TrimRight(strings.TrimSpace(targetBaseURL), "/")
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 25 * time.Second}
	}
	var writeMu sync.Mutex
	sendFrame := func(f TunnelFrame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return websocket.JSON.Send(wsConn, f)
	}

	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingDone:
				return
			case <-ticker.C:
				_ = sendFrame(TunnelFrame{Type: "ping"})
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		var frame TunnelFrame
		if err := websocket.JSON.Receive(wsConn, &frame); err != nil {
			return err
		}
		if frame.Type != "req" {
			continue
		}
		safePath, pErr := sanitizeProxyPath(frame.Path)
		if pErr != nil {
			_ = sendFrame(TunnelFrame{Type: "resp", RequestID: frame.RequestID, Status: http.StatusBadRequest, Error: pErr.Error()})
			continue
		}
		targetURL := cleanBase + safePath
		req, err := http.NewRequestWithContext(ctx, frame.Method, targetURL, bytes.NewReader(frame.Body))
		if err != nil {
			_ = sendFrame(TunnelFrame{Type: "resp", RequestID: frame.RequestID, Status: http.StatusBadRequest, Error: err.Error()})
			continue
		}
		for k, v := range frame.Headers {
			lk := strings.ToLower(k)
			if lk == "host" || lk == "connection" || lk == "transfer-encoding" {
				continue
			}
			req.Header.Set(k, v)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			_ = sendFrame(TunnelFrame{Type: "resp", RequestID: frame.RequestID, Status: http.StatusBadGateway, Error: err.Error()})
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()

		respHeaders := make(map[string]string)
		for k, vals := range resp.Header {
			lk := strings.ToLower(k)
			if lk == "connection" || lk == "transfer-encoding" || len(vals) == 0 {
				continue
			}
			respHeaders[k] = vals[0]
		}
		_ = sendFrame(TunnelFrame{
			Type:      "resp",
			RequestID: frame.RequestID,
			Status:    resp.StatusCode,
			Headers:   respHeaders,
			Body:      raw,
		})
	}
}

var _ = json.Marshal
