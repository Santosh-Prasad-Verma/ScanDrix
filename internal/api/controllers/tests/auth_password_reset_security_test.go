package controllers_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubResetAuthRepo struct {
	controllers.AuthRepository
	user *database.UserRecord
}

func (s *stubResetAuthRepo) GetUserByEmail(_ context.Context, email string) (*database.UserRecord, error) {
	if s.user != nil && strings.EqualFold(s.user.Email, email) {
		return s.user, nil
	}
	return nil, context.DeadlineExceeded
}

type recordingDetailsMailer struct {
	mailer.NoopSender
	mu           sync.Mutex
	detailsCalls []templates.PasswordResetDetails
}

func (m *recordingDetailsMailer) SendPasswordResetWithDetailsEmail(_ context.Context, recipientEmail string, details templates.PasswordResetDetails) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.LastRecipient = recipientEmail
	m.LastResetURL = details.ResetURL
	m.LastSubject = "Reset your ScanDrix Password"
	m.detailsCalls = append(m.detailsCalls, details)
	return nil
}

func (m *recordingDetailsMailer) snapshot() (string, []templates.PasswordResetDetails) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := append([]templates.PasswordResetDetails(nil), m.detailsCalls...)
	return m.LastResetURL, copied
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestForgotPasswordRedactsTokenLogs(t *testing.T) {
	var logBuf lockedLogBuffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
	})

	jwtSecret := "jwt-reset-log-redaction-secret-32b!!"
	authService := auth.NewAuthenticator(jwtSecret)
	repo := &stubResetAuthRepo{
		user: &database.UserRecord{
			UUID:     uuid.New(),
			Email:    "victim@scandrix.internal",
			Password: "$2a$10$abcdefghijklmnopqrstuvwxyz123456",
			Status:   "active",
		},
	}
	mailSpy := &recordingDetailsMailer{}

	ctrl := controllers.NewAuthController(authService, repo)
	ctrl.SetJWTSecret(jwtSecret)
	ctrl.SetMailer(mailSpy)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")

	req := httptest.NewRequest(http.MethodPost, "/forgot-password", bytes.NewBufferString(`{"email":"victim@scandrix.internal"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Chrome/130.0")
	req.RemoteAddr = "203.0.113.77:41234"
	w := httptest.NewRecorder()

	ctrl.Routes().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var resetURL string
	var detailsCalls []templates.PasswordResetDetails
	require.Eventually(t, func() bool {
		resetURL, detailsCalls = mailSpy.snapshot()
		return resetURL != "" && len(detailsCalls) == 1
	}, 2*time.Second, 10*time.Millisecond, "mailer must have received reset URL asynchronously")

	logs := logBuf.String()
	assert.NotContains(t, logs, "reset_url", "logs must never contain reset_url field")
	assert.NotContains(t, logs, "/reset-password?token=", "logs must never contain password reset URL path with token")
	assert.NotContains(t, logs, resetURL, "logs must never contain secret reset URL/token")
	if idx := strings.Index(resetURL, "token="); idx != -1 {
		secretToken := resetURL[idx+len("token="):]
		assert.NotEmpty(t, secretToken)
		assert.NotContains(t, logs, secretToken, "logs must never contain raw password reset token")
	}

	require.Len(t, detailsCalls, 1, "forgot-password should dispatch detailed reset notice")
	assert.Equal(t, "203.0.113.77", detailsCalls[0].IPAddress)
	assert.Contains(t, detailsCalls[0].Device, "Chrome/130.0")
}

func TestForgotPasswordRejectsHeaderOriginPoisoning(t *testing.T) {
	jwtSecret := "jwt-reset-origin-guard-secret-32b!"
	authService := auth.NewAuthenticator(jwtSecret)
	repo := &stubResetAuthRepo{
		user: &database.UserRecord{
			UUID:     uuid.New(),
			Email:    "victim@scandrix.internal",
			Password: "$2a$10$abcdefghijklmnopqrstuvwxyz123456",
			Status:   "active",
		},
	}
	mailSpy := &recordingDetailsMailer{}

	ctrl := controllers.NewAuthController(authService, repo)
	ctrl.SetJWTSecret(jwtSecret)
	ctrl.SetMailer(mailSpy)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")

	req := httptest.NewRequest(http.MethodPost, "/forgot-password", bytes.NewBufferString(`{"email":"victim@scandrix.internal"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://attacker-phish.example")
	req.Header.Set("Referer", "https://attacker-phish.example/trap")
	req.Header.Set("X-Frontend-URL", "https://attacker-phish.example")
	w := httptest.NewRecorder()

	ctrl.Routes().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var resetURL string
	require.Eventually(t, func() bool {
		resetURL, _ = mailSpy.snapshot()
		return resetURL != ""
	}, 2*time.Second, 10*time.Millisecond, "mailer must have received reset URL asynchronously")
	require.True(t, strings.HasPrefix(resetURL, "https://app.scandrix.dev/"),
		"reset link must use allowlisted frontend origin, got %s", resetURL)
	assert.NotContains(t, resetURL, "attacker-phish.example")
}
