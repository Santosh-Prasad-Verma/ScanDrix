package controllers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/pkg/models"
)

type stubWebhookSubStore struct {
	subs       map[uuid.UUID]map[uuid.UUID]models.OutboundWebhookSubscription
	secrets    map[uuid.UUID]string
	deliveries map[uuid.UUID][]models.OutboundWebhookDelivery
	audits     []string
}

func newStubWebhookSubStore() *stubWebhookSubStore {
	return &stubWebhookSubStore{
		subs:       make(map[uuid.UUID]map[uuid.UUID]models.OutboundWebhookSubscription),
		secrets:    make(map[uuid.UUID]string),
		deliveries: make(map[uuid.UUID][]models.OutboundWebhookDelivery),
	}
}

func (s *stubWebhookSubStore) ListOutboundWebhookSubscriptions(_ context.Context, wsID uuid.UUID) ([]models.OutboundWebhookSubscription, error) {
	out := make([]models.OutboundWebhookSubscription, 0)
	for _, sub := range s.subs[wsID] {
		out = append(out, sub)
	}
	return out, nil
}

func (s *stubWebhookSubStore) GetOutboundWebhookSubscription(_ context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookSubscription, error) {
	sub, ok := s.subs[wsID][subID]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	copySub := sub
	return &copySub, nil
}

func (s *stubWebhookSubStore) CreateOutboundWebhookSubscription(_ context.Context, wsID uuid.UUID, createdBy *uuid.UUID, name, targetURL, description string, events []string) (*models.OutboundWebhookSubscription, string, error) {
	if s.subs[wsID] == nil {
		s.subs[wsID] = make(map[uuid.UUID]models.OutboundWebhookSubscription)
	}
	id := uuid.New()
	plain := "whsec_stub_" + strings.ReplaceAll(id.String(), "-", "")
	now := time.Now().UTC()
	sub := models.OutboundWebhookSubscription{
		ID:           id,
		WorkspaceID:  wsID,
		Name:         name,
		URL:          targetURL,
		Description:  description,
		Events:       events,
		SecretPrefix: plain[:12] + "...",
		HasSecret:    true,
		Enabled:      true,
		CreatedBy:    createdBy,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	s.subs[wsID][id] = sub
	s.secrets[id] = plain
	return &sub, plain, nil
}

func (s *stubWebhookSubStore) UpdateOutboundWebhookSubscription(_ context.Context, wsID, subID uuid.UUID, name, targetURL, description *string, events []string, enabled *bool) (*models.OutboundWebhookSubscription, error) {
	sub, ok := s.subs[wsID][subID]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	if name != nil {
		sub.Name = *name
	}
	if targetURL != nil {
		sub.URL = *targetURL
	}
	if description != nil {
		sub.Description = *description
	}
	if events != nil {
		sub.Events = events
	}
	if enabled != nil {
		sub.Enabled = *enabled
	}
	sub.UpdatedAt = time.Now().UTC()
	s.subs[wsID][subID] = sub
	return &sub, nil
}

func (s *stubWebhookSubStore) DeleteOutboundWebhookSubscription(_ context.Context, wsID, subID uuid.UUID) error {
	if _, ok := s.subs[wsID][subID]; !ok {
		return pgx.ErrNoRows
	}
	delete(s.subs[wsID], subID)
	delete(s.secrets, subID)
	return nil
}

func (s *stubWebhookSubStore) RotateOutboundWebhookSecret(_ context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookSubscription, string, error) {
	sub, ok := s.subs[wsID][subID]
	if !ok {
		return nil, "", pgx.ErrNoRows
	}
	newSecret := "whsec_rot_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	sub.SecretPrefix = newSecret[:12] + "..."
	sub.HasSecret = true
	sub.UpdatedAt = time.Now().UTC()
	s.subs[wsID][subID] = sub
	s.secrets[subID] = newSecret
	return &sub, newSecret, nil
}

func (s *stubWebhookSubStore) GetOutboundWebhookTarget(_ context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookTarget, error) {
	sub, ok := s.subs[wsID][subID]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	return &models.OutboundWebhookTarget{
		Subscription:  sub,
		SigningSecret: s.secrets[subID],
	}, nil
}

func (s *stubWebhookSubStore) ListOutboundWebhookDeliveries(_ context.Context, wsID, subID uuid.UUID, limit, offset int) ([]models.OutboundWebhookDelivery, int, error) {
	all := s.deliveries[subID]
	var filtered []models.OutboundWebhookDelivery
	for _, d := range all {
		if d.WorkspaceID == wsID {
			filtered = append(filtered, d)
		}
	}
	total := len(filtered)
	if offset >= total {
		return []models.OutboundWebhookDelivery{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return filtered[offset:end], total, nil
}

func (s *stubWebhookSubStore) RecordOutboundWebhookDelivery(_ context.Context, rec *models.OutboundWebhookDelivery) error {
	rec.ID = uuid.New()
	rec.CreatedAt = time.Now().UTC()
	s.deliveries[rec.SubscriptionID] = append([]models.OutboundWebhookDelivery{*rec}, s.deliveries[rec.SubscriptionID]...)
	return nil
}

func (s *stubWebhookSubStore) InsertAuditLog(_ context.Context, _ uuid.UUID, _, _, _, action, _, _ string, _ []byte) error {
	s.audits = append(s.audits, action)
	return nil
}

func withWebhookAuth(req *http.Request, wsID uuid.UUID, role models.UserRole) *http.Request {
	ctx := auth.WithWorkspaceContext(req.Context(), wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "admin@acme.dev",
		Role:        role,
	})
	return req.WithContext(ctx)
}

func TestWebhookSubscriptionsController_ValidationRBACTenantAndSignedTestPing(t *testing.T) {
	store := newStubWebhookSubStore()
	strictCtrl := NewWebhookSubscriptionsController(store)
	strictRouter := chi.NewRouter()
	strictRouter.Mount("/webhook-subscriptions", strictCtrl.Routes())

	wsA := uuid.New()
	wsB := uuid.New()

	// 1. Member cannot create subscription (RoleGuard(RoleAdmin)).
	memberReq := withWebhookAuth(httptest.NewRequest(http.MethodPost, "/webhook-subscriptions", strings.NewReader(`{
		"name":"Blocked Member","url":"https://example.com/hook","events":["review.completed"]
	}`)), wsA, models.RoleMember)
	memberRec := httptest.NewRecorder()
	strictRouter.ServeHTTP(memberRec, memberReq)
	if memberRec.Code != http.StatusForbidden {
		t.Fatalf("expected member POST to fail 403, got %d: %s", memberRec.Code, memberRec.Body.String())
	}

	// 2. Strict netguard blocks http:// and RFC1918/metadata SSRF URLs.
	for _, badURL := range []string{
		"http://example.com/insecure",
		"https://169.254.169.254/latest/meta-data",
		"https://127.0.0.1/internal",
	} {
		ssrfReq := withWebhookAuth(httptest.NewRequest(http.MethodPost, "/webhook-subscriptions", strings.NewReader(`{
			"name":"SSRF","url":"`+badURL+`","events":["review.completed"]
		}`)), wsA, models.RoleAdmin)
		ssrfRec := httptest.NewRecorder()
		strictRouter.ServeHTTP(ssrfRec, ssrfReq)
		if ssrfRec.Code != http.StatusBadRequest {
			t.Fatalf("expected SSRF URL %q rejected with 400, got %d: %s", badURL, ssrfRec.Code, ssrfRec.Body.String())
		}
	}

	// 3. Unknown event key is rejected with 400.
	badEvReq := withWebhookAuth(httptest.NewRequest(http.MethodPost, "/webhook-subscriptions", strings.NewReader(`{
		"name":"Bad Event","url":"https://example.com/hook","events":["unknown.event"]
	}`)), wsA, models.RoleAdmin)
	badEvRec := httptest.NewRecorder()
	strictRouter.ServeHTTP(badEvRec, badEvReq)
	if badEvRec.Code != http.StatusBadRequest {
		t.Fatalf("expected unknown event rejected with 400, got %d", badEvRec.Code)
	}

	// 4. Local loopback receiver verifies HMAC-SHA256 signature on test ping + delivery history + rotation.
	var receivedSig, receivedTS string
	var receivedBody []byte
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedTS = r.Header.Get("X-ScanDrix-Timestamp")
		receivedSig = r.Header.Get("X-ScanDrix-Signature")
		receivedBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	loopCtrl := NewWebhookSubscriptionsController(store).WithNetguardOptions(netguard.Options{AllowHTTPLoopback: true})
	loopRouter := chi.NewRouter()
	loopRouter.Mount("/webhook-subscriptions", loopCtrl.Routes())

	createReq := withWebhookAuth(httptest.NewRequest(http.MethodPost, "/webhook-subscriptions", bytes.NewBufferString(`{
		"name":"CI Receiver","url":"`+receiver.URL+`","description":"Validations","events":["review.completed"]
	}`)), wsA, models.RoleAdmin)
	createRec := httptest.NewRecorder()
	loopRouter.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating subscription, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var createPayload struct {
		Subscription  models.OutboundWebhookSubscription `json:"subscription"`
		SigningSecret string                             `json:"signingSecret"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createPayload); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	subID := createPayload.Subscription.ID
	if !strings.HasPrefix(createPayload.SigningSecret, "whsec_") {
		t.Fatalf("expected plaintext whsec_ secret on create")
	}

	// Rotate secret and verify test ping signs with the new secret.
	rotReq := withWebhookAuth(httptest.NewRequest(http.MethodPost, "/webhook-subscriptions/"+subID.String()+"/rotate-secret", nil), wsA, models.RoleAdmin)
	rotRec := httptest.NewRecorder()
	loopRouter.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("expected 200 rotating secret, got %d: %s", rotRec.Code, rotRec.Body.String())
	}
	var rotPayload struct {
		SigningSecret string `json:"signingSecret"`
	}
	if err := json.Unmarshal(rotRec.Body.Bytes(), &rotPayload); err != nil || rotPayload.SigningSecret == createPayload.SigningSecret {
		t.Fatalf("expected rotated signing secret, got err=%v", err)
	}

	// Send test ping and verify HMAC-SHA256 matches rotated secret.
	testReq := withWebhookAuth(httptest.NewRequest(http.MethodPost, "/webhook-subscriptions/"+subID.String()+"/test", nil), wsA, models.RoleAdmin)
	testRec := httptest.NewRecorder()
	loopRouter.ServeHTTP(testRec, testReq)
	if testRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on test ping, got %d: %s", testRec.Code, testRec.Body.String())
	}
	mac := hmac.New(sha256.New, []byte(rotPayload.SigningSecret))
	mac.Write([]byte(receivedTS + "."))
	mac.Write(receivedBody)
	expectedSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if receivedSig != expectedSig {
		t.Fatalf("HMAC mismatch: got %s want %s", receivedSig, expectedSig)
	}

	// Tenant isolation: wsB cannot read deliveries or delete wsA's subscription.
	delivBReq := withWebhookAuth(httptest.NewRequest(http.MethodGet, "/webhook-subscriptions/"+subID.String()+"/deliveries", nil), wsB, models.RoleAdmin)
	delivBRec := httptest.NewRecorder()
	loopRouter.ServeHTTP(delivBRec, delivBReq)
	if delivBRec.Code != http.StatusNotFound {
		t.Fatalf("expected cross-tenant deliveries request to return 404, got %d", delivBRec.Code)
	}

	// wsA sees the recorded delivery via PaginatedEnvelope.
	delivAReq := withWebhookAuth(httptest.NewRequest(http.MethodGet, "/webhook-subscriptions/"+subID.String()+"/deliveries?page=1&limit=10", nil), wsA, models.RoleMember)
	delivARec := httptest.NewRecorder()
	loopRouter.ServeHTTP(delivARec, delivAReq)
	if delivARec.Code != http.StatusOK {
		t.Fatalf("expected 200 listing deliveries, got %d: %s", delivARec.Code, delivARec.Body.String())
	}
	var env PaginatedEnvelope[models.OutboundWebhookDelivery]
	if err := json.Unmarshal(delivARec.Body.Bytes(), &env); err != nil || env.Total != 1 || len(env.Data) != 1 || env.Data[0].Status != "delivered" {
		t.Fatalf("unexpected deliveries envelope: %+v err=%v", env, err)
	}
}
