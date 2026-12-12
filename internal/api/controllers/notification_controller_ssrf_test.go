package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

type spyNotifRawMailer struct {
	recipient string
	subject   string
	category  string
}

func (m *spyNotifRawMailer) SendRawHTML(_ context.Context, recipientEmail, subject, htmlBody, plainBody, category string) error {
	m.recipient = recipientEmail
	m.subject = subject
	m.category = category
	return nil
}

type spyNotifRepo struct {
	created  bool
	channels map[uuid.UUID]models.NotificationChannel
}

func (s *spyNotifRepo) ListNotificationChannels(_ context.Context, wsID uuid.UUID) ([]models.NotificationChannel, error) {
	var out []models.NotificationChannel
	for _, ch := range s.channels {
		if ch.WorkspaceID == wsID {
			out = append(out, ch)
		}
	}
	return out, nil
}

func (s *spyNotifRepo) CreateNotificationChannel(_ context.Context, wsID uuid.UUID, chType, target string, severity models.FindingSeverity) (*models.NotificationChannel, error) {
	s.created = true
	if s.channels == nil {
		s.channels = make(map[uuid.UUID]models.NotificationChannel)
	}
	ch := models.NotificationChannel{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Type:        chType,
		Target:      target,
		Severity:    severity,
		Enabled:     true,
	}
	s.channels[ch.ID] = ch
	return &ch, nil
}

func (s *spyNotifRepo) UpdateNotificationChannel(_ context.Context, wsID, channelID uuid.UUID, target string, severity models.FindingSeverity, enabled *bool) (*models.NotificationChannel, error) {
	if s.channels == nil {
		return nil, pgx.ErrNoRows
	}
	ch, ok := s.channels[channelID]
	if !ok || ch.WorkspaceID != wsID {
		return nil, pgx.ErrNoRows
	}
	if target != "" {
		ch.Target = target
	}
	if severity != "" {
		ch.Severity = severity
	}
	if enabled != nil {
		ch.Enabled = *enabled
	}
	s.channels[channelID] = ch
	return &ch, nil
}

func (s *spyNotifRepo) DeleteNotificationChannel(_ context.Context, wsID, channelID uuid.UUID) error {
	if s.channels == nil {
		return pgx.ErrNoRows
	}
	ch, ok := s.channels[channelID]
	if !ok || ch.WorkspaceID != wsID {
		return pgx.ErrNoRows
	}
	delete(s.channels, channelID)
	return nil
}

func TestNotificationControllerCreateChannelBlocksSSRF(t *testing.T) {
	repo := &spyNotifRepo{}
	ctrl := NewNotificationController(repo)
	router := ctrl.Routes()
	wsID := uuid.New()

	cases := []struct {
		name string
		body string
	}{
		{"loopback webhook", `{"type":"WEBHOOK","target":"http://127.0.0.1:8080/hook"}`},
		{"metadata webhook", `{"type":"WEBHOOK","target":"http://169.254.169.254/latest/meta-data/"}`},
		{"private slack", `{"type":"SLACK","target":"https://10.0.0.5/services/T/B/X"}`},
		{"plaintext discord", `{"type":"DISCORD","target":"http://discord.com/api/webhooks/1/2"}`},
		{"plaintext teams", `{"type":"TEAMS","target":"http://outlook.office.com/webhook/abc"}`},
		{"invalid email", `{"type":"EMAIL","target":"not-an-email"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/channels", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: expected 400 Bad Request, got %d (body %q)", tc.name, rec.Code, rec.Body.String())
			}
			if repo.created {
				t.Errorf("%s: repository CreateNotificationChannel must not be called for blocked target", tc.name)
			}
		})
	}
}

func TestNotificationControllerChannelLifecycleAndRoutingBatch(t *testing.T) {
	repo := &spyNotifRepo{}
	ctrl := NewNotificationController(repo)
	router := ctrl.Routes()
	wsID := uuid.New()

	// 1. Create EMAIL alert channel
	req := httptest.NewRequest(http.MethodPost, "/channels", strings.NewReader(`{"type":"email","target":"alerts@acme.com","severity_filter":"critical"}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating EMAIL channel, got %d (%s)", rec.Code, rec.Body.String())
	}

	channels, _ := repo.ListNotificationChannels(context.Background(), wsID)
	if len(channels) != 1 || channels[0].Type != "EMAIL" || channels[0].Severity != models.SeverityCritical {
		t.Fatalf("unexpected persisted channel: %+v", channels)
	}
	chID := channels[0].ID

	// 2. Test EMAIL channel fails honestly with 503 when no mailer is configured
	testReq := httptest.NewRequest(http.MethodPost, "/channels/"+chID.String()+"/test", nil)
	testReq = testReq.WithContext(auth.WithWorkspaceContext(testReq.Context(), wsID))
	testRec := httptest.NewRecorder()
	router.ServeHTTP(testRec, testReq)
	if testRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when mailer unavailable, got %d (%s)", testRec.Code, testRec.Body.String())
	}

	// 3. Test EMAIL channel succeeds when real EmailSender is wired
	spyMail := &spyNotifRawMailer{}
	ctrl.WithMailer(spyMail)
	testReq2 := httptest.NewRequest(http.MethodPost, "/channels/"+chID.String()+"/test", nil)
	testReq2 = testReq2.WithContext(auth.WithWorkspaceContext(testReq2.Context(), wsID))
	testRec2 := httptest.NewRecorder()
	router.ServeHTTP(testRec2, testReq2)
	if testRec2.Code != http.StatusOK || spyMail.recipient != "alerts@acme.com" {
		t.Fatalf("expected 200 and delivery to alerts@acme.com, got %d (%s) mail=%+v", testRec2.Code, testRec2.Body.String(), spyMail)
	}

	// 4. PATCH toggles enabled and updates severity
	patchReq := httptest.NewRequest(http.MethodPatch, "/channels/"+chID.String(), strings.NewReader(`{"enabled":false,"severity_filter":"MEDIUM"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchReq = patchReq.WithContext(auth.WithWorkspaceContext(patchReq.Context(), wsID))
	patchRec := httptest.NewRecorder()
	router.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK || repo.channels[chID].Enabled || repo.channels[chID].Severity != models.SeverityMedium {
		t.Fatalf("expected PATCH to update channel, got %d %+v", patchRec.Code, repo.channels[chID])
	}

	// 5. PUT /routing-rules accepts batch rules array from dashboard
	batchReq := httptest.NewRequest(http.MethodPut, "/routing-rules", strings.NewReader(`{"rules":[{"event":"review.completed","role":"owner","channels":{"slack":true,"email":true}}]}`))
	batchReq.Header.Set("Content-Type", "application/json")
	batchReq = batchReq.WithContext(auth.WithWorkspaceContext(batchReq.Context(), wsID))
	batchRec := httptest.NewRecorder()
	router.ServeHTTP(batchRec, batchReq)
	if batchRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for routing-rules batch save, got %d (%s)", batchRec.Code, batchRec.Body.String())
	}

	// 6. DELETE removes channel
	delReq := httptest.NewRequest(http.MethodDelete, "/channels/"+chID.String(), nil)
	delReq = delReq.WithContext(auth.WithWorkspaceContext(delReq.Context(), wsID))
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK || len(repo.channels) != 0 {
		t.Fatalf("expected DELETE to remove channel, got %d (%s)", delRec.Code, delRec.Body.String())
	}
}

func TestNotificationControllerDiscordAndSlackCreateAndList(t *testing.T) {
	repo := &spyNotifRepo{}
	ctrl := NewNotificationController(repo)
	router := ctrl.Routes()
	wsID := uuid.New()

	for _, tc := range []struct {
		typ    string
		target string
	}{
		{"DISCORD", "https://discord.com/api/webhooks/123456/token-abc"},
		{"SLACK", "https://hooks.slack.com/services/T000/B000/XXX"},
	} {
		body, _ := json.Marshal(map[string]any{
			"type":            tc.typ,
			"target":          tc.target,
			"severity_filter": "INFO",
		})
		req := httptest.NewRequest(http.MethodPost, "/channels", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 creating %s channel, got %d (%s)", tc.typ, rec.Code, rec.Body.String())
		}
	}

	listReq := httptest.NewRequest(http.MethodGet, "/channels", nil)
	listReq = listReq.WithContext(auth.WithWorkspaceContext(listReq.Context(), wsID))
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 listing channels, got %d (%s)", listRec.Code, listRec.Body.String())
	}
	var listed []map[string]any
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("expected JSON array of channels, got %s: %v", listRec.Body.String(), err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 channels returned, got %d (%s)", len(listed), listRec.Body.String())
	}
}
