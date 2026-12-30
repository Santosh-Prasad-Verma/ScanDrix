package controllers

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/integrations/discord"
	"github.com/scandrix/backend/internal/integrations/slack"
	"github.com/scandrix/backend/pkg/models"
	"strings"
)

func TestChatOpsController_SignaturesAndRBAC(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	slackSecret := "slack_test_signing_secret"
	ctrl := NewChatOpsController(nil, nil, "https://app.scandrix.dev", slackSecret, "teams_secret", hex.EncodeToString(pub), "app-1")

	// 1. Slack url_verification requires valid HMAC signature
	sBody := []byte(`{"type":"url_verification","challenge":"chk_123"}`)
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(slackSecret))
	mac.Write([]byte("v0:" + ts + ":" + string(sBody)))
	sig := "v0=" + hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/webhooks/slack/events", bytes.NewReader(sBody))
	req.Header.Set(slack.HeaderSlackTimestamp, ts)
	req.Header.Set(slack.HeaderSlackSignature, sig)
	rec := httptest.NewRecorder()
	ctrl.HandleSlackEvents(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("chk_123")) {
		t.Fatalf("Slack url_verification failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Discord Ed25519 PING returns {"type":1}
	dBody := []byte(`{"type":1}`)
	dSig := ed25519.Sign(priv, append([]byte(ts), dBody...))
	dReq := httptest.NewRequest(http.MethodPost, "/webhooks/discord/interactions", bytes.NewReader(dBody))
	dReq.Header.Set(discord.HeaderDiscordTimestamp, ts)
	dReq.Header.Set(discord.HeaderDiscordSignature, hex.EncodeToString(dSig))
	dRec := httptest.NewRecorder()
	ctrl.HandleDiscordInteractions(dRec, dReq)
	if dRec.Code != http.StatusOK || !bytes.Contains(dRec.Body.Bytes(), []byte(`"type":1`)) {
		t.Fatalf("Discord PING failed: code=%d body=%s", dRec.Code, dRec.Body.String())
	}

	// 3. RBAC rejects Viewer on protected /chatops/channels/approval
	pe := rbac.NewPolicyEngine()
	router := ctrl.ProtectedRoutes(pe)
	if r := invokeControllerAs(router, uuid.New(), uuid.New(), models.RoleViewer, http.MethodPut, "/channels/approval", `{}`); r.Code != http.StatusForbidden {
		t.Fatalf("Viewer PUT /channels/approval expected 403, got %d", r.Code)
	}

	// 4. Query param ?workspace_id= on Teams/Discord webhooks must NOT bypass binding verification (SEC-005)
	spoofWS := uuid.New()
	tBody := []byte(`{"type":"message","id":"act-1","text":"focus","channelData":{"tenant":{"id":"tenant-unbound"}},"conversation":{"id":"conv-1","conversationType":"personal"},"from":{"id":"u-1","name":"Alice"}}`)
	tReq := httptest.NewRequest(http.MethodPost, "/webhooks/teams/messages?workspace_id="+spoofWS.String(), bytes.NewReader(tBody))
	tReq.Header.Set("Authorization", "Bearer teams_secret")
	tRec := httptest.NewRecorder()
	ctrl.HandleTeamsMessages(tRec, tReq)
	if tRec.Code != http.StatusOK || !strings.Contains(tRec.Body.String(), "not linked to a ScanDrix workspace yet") {
		t.Fatalf("Teams webhook accepted spoofed query workspace_id: code=%d body=%s", tRec.Code, tRec.Body.String())
	}

	dCmdBody := []byte(`{"type":2,"token":"tok-1","guild_id":"","channel_id":"dm-1","user":{"id":"du-1","username":"bob"},"data":{"name":"focus"}}`)
	dCmdSig := ed25519.Sign(priv, append([]byte(ts), dCmdBody...))
	dCmdReq := httptest.NewRequest(http.MethodPost, "/webhooks/discord/interactions?workspace_id="+spoofWS.String(), bytes.NewReader(dCmdBody))
	dCmdReq.Header.Set(discord.HeaderDiscordTimestamp, ts)
	dCmdReq.Header.Set(discord.HeaderDiscordSignature, hex.EncodeToString(dCmdSig))
	dCmdRec := httptest.NewRecorder()
	ctrl.HandleDiscordInteractions(dCmdRec, dCmdReq)
	if dCmdRec.Code != http.StatusOK || !strings.Contains(dCmdRec.Body.String(), "not linked to a ScanDrix workspace yet") {
		t.Fatalf("Discord webhook accepted spoofed query workspace_id: code=%d body=%s", dCmdRec.Code, dCmdRec.Body.String())
	}

	// 5. Status reports Teams configured when TEAMS_APP_ID fallback is set
	t.Setenv("MICROSOFT_APP_ID", "")
	t.Setenv("TEAMS_APP_ID", "teams-app-123")
	statusCtrl := NewChatOpsController(nil, nil, "https://app.scandrix.dev", "", "", "", "")
	stRouter := statusCtrl.ProtectedRoutes(pe)
	stRec := invokeControllerAs(stRouter, uuid.New(), uuid.New(), models.RoleMember, http.MethodGet, "/status", "")
	if stRec.Code != http.StatusOK || !strings.Contains(stRec.Body.String(), `"teams_configured":true`) {
		t.Fatalf("expected teams_configured=true via TEAMS_APP_ID fallback, got %d (%s)", stRec.Code, stRec.Body.String())
	}
}
