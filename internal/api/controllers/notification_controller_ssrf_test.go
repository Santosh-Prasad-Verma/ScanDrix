package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

type spyNotifRepo struct {
	created bool
}

func (s *spyNotifRepo) ListNotificationChannels(_ context.Context, _ uuid.UUID) ([]models.NotificationChannel, error) {
	return nil, nil
}

func (s *spyNotifRepo) CreateNotificationChannel(_ context.Context, wsID uuid.UUID, chType, target string, severity models.FindingSeverity) (*models.NotificationChannel, error) {
	s.created = true
	return &models.NotificationChannel{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Type:        chType,
		Target:      target,
		Severity:    severity,
		Enabled:     true,
	}, nil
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
