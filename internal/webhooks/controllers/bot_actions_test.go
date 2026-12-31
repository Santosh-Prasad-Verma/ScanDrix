package controllers_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/chatops"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/internal/webhooks/controllers"
	"github.com/scandrix/backend/pkg/models"
)

func generateSlackHeaders(secret string, body []byte) (string, string) {
	ts := fmt.Sprintf("%d", time.Now().UTC().Unix())
	base := fmt.Sprintf("v0:%s:%s", ts, string(body))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(base))
	sig := "v0=" + hex.EncodeToString(mac.Sum(nil))
	return sig, ts
}

func TestSlackAction_ApprovePR(t *testing.T) {
	secret := "test_slack_signing_secret_123"
	ctrl := controllers.NewBotActionsController(nil, secret, "")

	payloadJSON := `{
		"type": "block_actions",
		"user": {"id": "U123", "username": "alice"},
		"actions": [
			{
				"action_id": "approve_pr",
				"value": "{\"repo\":\"acme/platform\",\"pr_number\":42,\"action\":\"approve_pr\"}"
			}
		]
	}`

	form := url.Values{}
	form.Set("payload", payloadJSON)
	rawBody := form.Encode()

	sig, ts := generateSlackHeaders(secret, []byte(rawBody))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/slack/actions", bytes.NewBufferString(rawBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Signature", sig)
	req.Header.Set("X-Slack-Request-Timestamp", ts)

	rr := httptest.NewRecorder()
	ctrl.HandleSlackActions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}

	body := rr.Body.String()
	if !strings.Contains(body, "APPROVED") || !strings.Contains(body, "alice") {
		t.Errorf("unexpected Slack response body: %s", body)
	}
}

func TestSlackAction_InvalidSignature(t *testing.T) {
	secret := "test_slack_signing_secret_123"
	ctrl := controllers.NewBotActionsController(nil, secret, "")

	rawBody := "payload={}"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/slack/actions", bytes.NewBufferString(rawBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Signature", "v0=bad_signature")
	req.Header.Set("X-Slack-Request-Timestamp", fmt.Sprintf("%d", time.Now().UTC().Unix()))

	rr := httptest.NewRecorder()
	ctrl.HandleSlackActions(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for bad signature, got %d", rr.Code)
	}
}

func TestSlackAction_RequestChanges(t *testing.T) {
	secret := "test_slack_signing_secret_123"
	ctrl := controllers.NewBotActionsController(nil, secret, "")

	payloadJSON := `{
		"type": "block_actions",
		"user": {"id": "U456", "username": "bob"},
		"actions": [
			{
				"action_id": "request_changes",
				"value": "{\"repo\":\"acme/frontend\",\"pr_number\":99,\"action\":\"request_changes\"}"
			}
		]
	}`

	form := url.Values{}
	form.Set("payload", payloadJSON)
	rawBody := form.Encode()

	sig, ts := generateSlackHeaders(secret, []byte(rawBody))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/slack/actions", bytes.NewBufferString(rawBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Signature", sig)
	req.Header.Set("X-Slack-Request-Timestamp", ts)

	rr := httptest.NewRecorder()
	ctrl.HandleSlackActions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}

	body := rr.Body.String()
	if !strings.Contains(body, "CHANGES REQUESTED") || !strings.Contains(body, "bob") {
		t.Errorf("expected CHANGES REQUESTED response, got: %s", body)
	}
}

func TestTeamsAction_ApprovePR(t *testing.T) {
	secret := "teams_shared_token_999"
	ctrl := controllers.NewBotActionsController(nil, "", secret)

	teamsPayload := map[string]any{
		"type": "invoke",
		"name": "adaptiveCard/action",
		"from": map[string]any{
			"id":   "teams-user-1",
			"name": "Carol Danvers",
		},
		"value": map[string]any{
			"action":    "approve_pr",
			"repo":      "acme/core-api",
			"pr_number": 15,
		},
	}
	bodyBytes, _ := json.Marshal(teamsPayload)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/teams/actions", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)

	rr := httptest.NewRecorder()
	ctrl.HandleTeamsActions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}

	body := rr.Body.String()
	if !strings.Contains(body, "APPROVED") || !strings.Contains(body, "Carol Danvers") {
		t.Errorf("expected Adaptive Card response with approval, got: %s", body)
	}
}

func TestTeamsAction_Unauthorized(t *testing.T) {
	secret := "teams_shared_token_999"
	ctrl := controllers.NewBotActionsController(nil, "", secret)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/teams/actions", bytes.NewBufferString("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer invalid_token")

	rr := httptest.NewRecorder()
	ctrl.HandleTeamsActions(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", rr.Code)
	}
}

func TestBotActions_FailClosedEmptySecrets(t *testing.T) {
	ctrl := controllers.NewBotActionsController(nil, "", "")

	slackReq := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/slack/actions", bytes.NewBufferString(`payload={"actions":[]}`))
	slackReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	slackRR := httptest.NewRecorder()
	ctrl.HandleSlackActions(slackRR, slackReq)
	if slackRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected Slack handler with empty secret to fail closed with 401, got %d (%s)", slackRR.Code, slackRR.Body.String())
	}

	teamsReq := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/teams/actions", bytes.NewBufferString(`{"value":{"action":"approve_pr"}}`))
	teamsReq.Header.Set("Content-Type", "application/json")
	teamsRR := httptest.NewRecorder()
	ctrl.HandleTeamsActions(teamsRR, teamsReq)
	if teamsRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected Teams handler with empty secret to fail closed with 401, got %d (%s)", teamsRR.Code, teamsRR.Body.String())
	}
}

func TestBotActions_OversizedPayloadRejected413(t *testing.T) {
	ctrl := controllers.NewBotActionsController(nil, "slack-sec", "teams-sec")
	oversized := bytes.Repeat([]byte("a"), (2<<20)+1024)

	slackReq := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/slack/actions", bytes.NewReader(oversized))
	slackRR := httptest.NewRecorder()
	ctrl.HandleSlackActions(slackRR, slackReq)
	if slackRR.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Request Entity Too Large for oversized Slack payload, got %d", slackRR.Code)
	}

	teamsReq := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/teams/actions", bytes.NewReader(oversized))
	teamsRR := httptest.NewRecorder()
	ctrl.HandleTeamsActions(teamsRR, teamsReq)
	if teamsRR.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Request Entity Too Large for oversized Teams payload, got %d", teamsRR.Code)
	}
}

func TestBotActions_ErrorResponsesSanitized(t *testing.T) {
	slackSec := "slack-sec-123"
	teamsSec := "teams-sec-123"
	ctrl := controllers.NewBotActionsController(nil, slackSec, teamsSec)

	// 1. Bad Slack signature must not leak mismatch/header internals
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/slack/actions", bytes.NewBufferString("payload={}"))
	req1.Header.Set("X-Slack-Signature", "v0=bad")
	req1.Header.Set("X-Slack-Request-Timestamp", fmt.Sprintf("%d", time.Now().UTC().Unix()))
	rr1 := httptest.NewRecorder()
	ctrl.HandleSlackActions(rr1, req1)
	if rr1.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr1.Code)
	}
	if strings.Contains(rr1.Body.String(), "mismatch") || strings.Contains(rr1.Body.String(), "skew") {
		t.Fatalf("unauthorized Slack error leaked internal detail: %q", rr1.Body.String())
	}

	// 2. Malformed Slack payload with valid signature must not leak decode error details
	badForm := "payload=not-json"
	sig, ts := generateSlackHeaders(slackSec, []byte(badForm))
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/slack/actions", bytes.NewBufferString(badForm))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.Header.Set("X-Slack-Signature", sig)
	req2.Header.Set("X-Slack-Request-Timestamp", ts)
	rr2 := httptest.NewRecorder()
	ctrl.HandleSlackActions(rr2, req2)
	if rr2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rr2.Code)
	}
	if strings.Contains(rr2.Body.String(), "failed to decode") || strings.Contains(rr2.Body.String(), "invalid character") {
		t.Fatalf("bad request Slack error leaked internal detail: %q", rr2.Body.String())
	}

	// 3. Bad Teams auth must not leak internal validation string
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/teams/actions", bytes.NewBufferString("{}"))
	req3.Header.Set("Authorization", "Bearer wrong")
	rr3 := httptest.NewRecorder()
	ctrl.HandleTeamsActions(rr3, req3)
	if rr3.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr3.Code)
	}
	if strings.Contains(rr3.Body.String(), "validation failed") || strings.Contains(rr3.Body.String(), "missing authorization") {
		t.Fatalf("unauthorized Teams error leaked internal detail: %q", rr3.Body.String())
	}

	// 4. Malformed Teams JSON with valid auth must not leak json parser error
	req4 := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/teams/actions", bytes.NewBufferString("{bad-json"))
	req4.Header.Set("Authorization", "Bearer "+teamsSec)
	rr4 := httptest.NewRecorder()
	ctrl.HandleTeamsActions(rr4, req4)
	if rr4.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rr4.Code)
	}
	if strings.Contains(rr4.Body.String(), "unmarshal") || strings.Contains(rr4.Body.String(), "invalid character") {
		t.Fatalf("bad request Teams error leaked internal detail: %q", rr4.Body.String())
	}
}

type mockBotAuthzStore struct {
	bindings map[string]uuid.UUID
	approved map[string]bool
	links    map[string]*triage.UserSlackLink
	roles    map[uuid.UUID]struct {
		role   string
		active bool
	}
}

func (m *mockBotAuthzStore) ResolveWorkspaceBinding(_ context.Context, p chatops.Provider, id string) (uuid.UUID, error) {
	return m.bindings[string(p)+":"+id], nil
}
func (m *mockBotAuthzStore) ResolveWorkspaceForSlackTeam(context.Context, string) (uuid.UUID, error) {
	return uuid.Nil, nil
}
func (m *mockBotAuthzStore) IsChannelApproved(_ context.Context, wsID uuid.UUID, p chatops.Provider, tID, cID string) (bool, error) {
	return m.approved[wsID.String()+":"+string(p)+":"+tID+":"+cID], nil
}
func (m *mockBotAuthzStore) GetWorkspaceMemberRole(_ context.Context, _, userID uuid.UUID) (string, bool, error) {
	r, ok := m.roles[userID]
	if !ok {
		return "", false, nil
	}
	return r.role, r.active, nil
}
func (m *mockBotAuthzStore) ResolveSlackUserByExternalID(_ context.Context, wsID uuid.UUID, teamID, slackUserID string) (*triage.UserSlackLink, error) {
	return m.links[wsID.String()+":"+teamID+":"+slackUserID], nil
}

type mockBotActionRepo struct {
	outboxCount  int
	resolvedKeys []string
}

func (r *mockBotActionRepo) InsertOutboxEvent(context.Context, *models.OutboxRecord) error {
	r.outboxCount++
	return nil
}
func (r *mockBotActionRepo) ResolveFindingByTicketKey(_ context.Context, _ uuid.UUID, _, key, _, _ string) (int, error) {
	r.resolvedKeys = append(r.resolvedKeys, key)
	return 1, nil
}

func TestBotActions_EnforceTenantBindingAndMemberRBAC(t *testing.T) {
	wsBound := uuid.New()
	wsOther := uuid.New()
	viewerID := uuid.New()
	memberID := uuid.New()

	authz := &mockBotAuthzStore{
		bindings: map[string]uuid.UUID{
			"slack:T_OK":      wsBound,
			"teams:TENANT_OK": wsBound,
		},
		approved: map[string]bool{
			wsBound.String() + ":teams:TENANT_OK:CH_APPROVED": true,
		},
		links: map[string]*triage.UserSlackLink{
			wsBound.String() + ":T_OK:U_VIEWER": {UserID: viewerID},
			wsBound.String() + ":T_OK:U_MEMBER": {UserID: memberID},
		},
		roles: map[uuid.UUID]struct {
			role   string
			active bool
		}{
			viewerID: {role: "viewer", active: true},
			memberID: {role: "member", active: true},
		},
	}
	repo := &mockBotActionRepo{}
	ctrl := controllers.NewBotActionsController(nil, "slack-sec", "teams-sec").WithAuthzStore(authz, repo)

	doSlack := func(teamID, userID, valJSON string) *httptest.ResponseRecorder {
		form := url.Values{}
		form.Set("payload", fmt.Sprintf(`{"type":"block_actions","team":{"id":%q},"user":{"id":%q,"username":"actor"},"actions":[{"action_id":"approve_pr","value":%q}]}`, teamID, userID, valJSON))
		rawBody := form.Encode()
		sig, ts := generateSlackHeaders("slack-sec", []byte(rawBody))
		req := httptest.NewRequest(http.MethodPost, "/slack/actions", bytes.NewBufferString(rawBody))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Slack-Signature", sig)
		req.Header.Set("X-Slack-Request-Timestamp", ts)
		rr := httptest.NewRecorder()
		ctrl.HandleSlackActions(rr, req)
		return rr
	}

	// 1. Unlinked Slack user rejected (403)
	if rr := doSlack("T_OK", "U_UNLINKED", fmt.Sprintf(`{"workspace_id":%q,"repo":"acme/api","pr_number":1}`, wsBound)); rr.Code != http.StatusForbidden {
		t.Fatalf("expected unlinked Slack user 403, got %d", rr.Code)
	}
	// 2. Spoofed cross-workspace ID rejected (403)
	if rr := doSlack("T_OK", "U_MEMBER", fmt.Sprintf(`{"workspace_id":%q,"repo":"acme/api","pr_number":1}`, wsOther)); rr.Code != http.StatusForbidden {
		t.Fatalf("expected workspace mismatch 403, got %d", rr.Code)
	}
	// 3. Viewer role rejected for approve_pr (403)
	if rr := doSlack("T_OK", "U_VIEWER", fmt.Sprintf(`{"workspace_id":%q,"repo":"acme/api","pr_number":1}`, wsBound)); rr.Code != http.StatusForbidden {
		t.Fatalf("expected viewer Slack user 403, got %d", rr.Code)
	}
	// 4. Linked active Member succeeds (200)
	if rr := doSlack("T_OK", "U_MEMBER", fmt.Sprintf(`{"workspace_id":%q,"repo":"acme/api","pr_number":1}`, wsBound)); rr.Code != http.StatusOK {
		t.Fatalf("expected linked member Slack approve_pr 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 5. Teams unapproved channel rejected (403), Entra #EXT# guest rejected (403), approved channel accepted (200)
	doTeams := func(tenantID, channelID, aadID, wsClaim string) *httptest.ResponseRecorder {
		payload := map[string]any{
			"type":         "invoke",
			"from":         map[string]any{"id": aadID, "aadObjectId": aadID, "name": "Teams User"},
			"channelData":  map[string]any{"tenant": map[string]any{"id": tenantID}},
			"conversation": map[string]any{"id": channelID},
			"value":        map[string]any{"action": "approve_pr", "repo": "acme/api", "pr_number": 9, "workspace_id": wsClaim},
		}
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/teams/actions", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer teams-sec")
		rr := httptest.NewRecorder()
		ctrl.HandleTeamsActions(rr, req)
		return rr
	}
	if rr := doTeams("TENANT_OK", "CH_APPROVED", "guest#EXT#@evil.com", wsBound.String()); rr.Code != http.StatusForbidden {
		t.Fatalf("expected Entra #EXT# guest 403, got %d", rr.Code)
	}
	if rr := doTeams("TENANT_OK", "CH_UNAPPROVED", "aad-1", wsBound.String()); rr.Code != http.StatusForbidden {
		t.Fatalf("expected unapproved Teams channel 403, got %d", rr.Code)
	}
	if rr := doTeams("TENANT_OK", "CH_APPROVED", "aad-1", wsBound.String()); rr.Code != http.StatusOK {
		t.Fatalf("expected approved Teams channel 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if repo.outboxCount != 2 {
		t.Fatalf("expected exactly 2 outbox events recorded after authorized actions, got %d", repo.outboxCount)
	}

	// 6. Replaying identical Slack and Teams interactions must be deduplicated without new outbox writes
	if rr := doSlack("T_OK", "U_MEMBER", fmt.Sprintf(`{"workspace_id":%q,"repo":"acme/api","pr_number":1}`, wsBound)); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "duplicate_ignored") {
		t.Fatalf("expected Slack replay duplicate_ignored 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := doTeams("TENANT_OK", "CH_APPROVED", "aad-1", wsBound.String()); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "duplicate_ignored") {
		t.Fatalf("expected Teams replay duplicate_ignored 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if repo.outboxCount != 2 {
		t.Fatalf("expected outbox count to remain 2 after replayed actions, got %d", repo.outboxCount)
	}
}
