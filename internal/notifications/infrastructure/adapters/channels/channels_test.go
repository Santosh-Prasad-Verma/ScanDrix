package channels_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/channels"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
)

func TestSlackAndDiscordAndWebhookAdapters(t *testing.T) {
	ctx := context.Background()

	var receivedSlackBody string
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		receivedSlackBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer slackServer.Close()

	var receivedDiscordBody string
	discordServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		receivedDiscordBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer discordServer.Close()

	var receivedWebhookBody string
	var receivedSignature string
	webhookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedSignature = r.Header.Get("X-ScanDrix-Signature")
		b, _ := io.ReadAll(r.Body)
		receivedWebhookBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookServer.Close()

	var receivedTeamsBody string
	teamsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		receivedTeamsBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer teamsServer.Close()

	deliveryCtx := contracts.DeliveryContext{
		DeliveryID:     uuid.New().String(),
		UserID:         uuid.New().String(),
		UserEmail:      "team@scandrix.dev",
		UserRole:       "admin",
		OrganizationID: uuid.New().String(),
		Event:          catalog.EventReviewFailed,
		Criticality:    enums.CriticalityTransactional,
		Title:          "Code review failed",
		Body:           "Drixy could not complete analysis due to syntax error in Go file.",
		CtaURL:         "https://app.scandrix.dev/reviews/123",
		Category:       "review",
		Metadata: map[string]interface{}{
			"slackWebhookUrl":   slackServer.URL,
			"discordWebhookUrl": discordServer.URL,
			"teamsWebhookUrl":   teamsServer.URL,
			"webhookUrl":        webhookServer.URL,
			"webhookSecret":     "test-secret-key-123",
		},
		CorrelationID: "corr-xyz",
	}

	// Local test servers listen on 127.0.0.1 HTTP; pass explicit test-only netguard
	// loopback allowance (production New* constructors default to BlockPrivateNetworks: true).
	loopbackOpts := netguard.Options{AllowHTTPLoopback: true}

	// 1. Slack
	slackAdapter := channels.NewSlackChannelAdapterWithOptions("", loopbackOpts)
	if err := slackAdapter.Deliver(ctx, deliveryCtx); err != nil {
		t.Fatalf("slack delivery failed: %v", err)
	}
	if !strings.Contains(receivedSlackBody, "Code review failed") || !strings.Contains(receivedSlackBody, "ScanDrix Code Review") {
		t.Fatalf("unexpected slack payload: %s", receivedSlackBody)
	}

	// 2. Discord
	discordAdapter := channels.NewDiscordChannelAdapterWithOptions("", loopbackOpts)
	if err := discordAdapter.Deliver(ctx, deliveryCtx); err != nil {
		t.Fatalf("discord delivery failed: %v", err)
	}
	if !strings.Contains(receivedDiscordBody, "ScanDrix Code Review") || !strings.Contains(receivedDiscordBody, "Code review failed") {
		t.Fatalf("unexpected discord payload: %s", receivedDiscordBody)
	}

	// 3. Webhook
	webhookAdapter := channels.NewWebhookChannelAdapterWithOptions("", "", loopbackOpts)
	if err := webhookAdapter.Deliver(ctx, deliveryCtx); err != nil {
		t.Fatalf("webhook delivery failed: %v", err)
	}
	if !strings.HasPrefix(receivedSignature, "sha256=") {
		t.Fatalf("expected HMAC-SHA256 signature header, got: %s", receivedSignature)
	}
	if !strings.Contains(receivedWebhookBody, "Code review failed") {
		t.Fatalf("unexpected webhook payload: %s", receivedWebhookBody)
	}

	// 4. Teams
	teamsAdapter := channels.NewTeamsChannelAdapterWithOptions("", loopbackOpts)
	if err := teamsAdapter.Deliver(ctx, deliveryCtx); err != nil {
		t.Fatalf("teams delivery failed: %v", err)
	}
	if !strings.Contains(receivedTeamsBody, "MessageCard") || !strings.Contains(receivedTeamsBody, "Code review failed") {
		t.Fatalf("unexpected teams payload: %s", receivedTeamsBody)
	}
}

func TestEmailChannelAdapter_StrictSplitRoutesPRReviewAndAuthRails(t *testing.T) {
	ctx := context.Background()
	authProvider := email_providers.NewMemoryEmailProvider()
	prReviewProvider := email_providers.NewMemoryEmailProvider()
	registry := channels.NewEmailTemplateRegistry("https://app.scandrix.dev")

	adapter := channels.NewEmailChannelAdapter(authProvider, registry)
	adapter.SetPRReviewProvider(prReviewProvider, true)

	// 1. Auth event routes strictly through auth/transactional provider (Resend/Brevo).
	if err := adapter.Deliver(ctx, contracts.DeliveryContext{
		DeliveryID:     uuid.New().String(),
		UserID:         uuid.New().String(),
		UserEmail:      "alice@acme.dev",
		OrganizationID: uuid.New().String(),
		Event:          catalog.EventAuthEmailConfirmation,
		Criticality:    enums.CriticalityTransactional,
		Metadata: map[string]any{
			"confirmUrl": "https://app.scandrix.dev/confirm?t=1",
		},
	}); err != nil {
		t.Fatalf("auth event delivery failed: %v", err)
	}
	if len(authProvider.Sent) != 1 || len(prReviewProvider.Sent) != 0 {
		t.Fatalf("expected auth event on auth rail only, got auth=%d pr=%d", len(authProvider.Sent), len(prReviewProvider.Sent))
	}

	// 2. PR review event routes strictly through PR review provider (MailerSend..Mailgun).
	if err := adapter.Deliver(ctx, contracts.DeliveryContext{
		DeliveryID:     uuid.New().String(),
		UserID:         uuid.New().String(),
		UserEmail:      "dev@acme.dev",
		OrganizationID: uuid.New().String(),
		Event:          catalog.EventReviewCompleted,
		Criticality:    enums.CriticalityTransactional,
		Metadata: map[string]any{
			"repoName": "scandrix/core",
			"prNumber": 42,
			"prTitle":  "Harden auth split",
			"verdict":  "approved",
		},
	}); err != nil {
		t.Fatalf("PR review event delivery failed: %v", err)
	}
	if len(authProvider.Sent) != 1 || len(prReviewProvider.Sent) != 1 {
		t.Fatalf("expected PR review event on PR rail only, got auth=%d pr=%d", len(authProvider.Sent), len(prReviewProvider.Sent))
	}

	// 3. Strict split refuses falling back from PR review events to auth rail when PR rail is absent.
	strictNoPR := channels.NewEmailChannelAdapter(authProvider, registry)
	strictNoPR.SetPRReviewProvider(nil, true)
	if err := strictNoPR.Deliver(ctx, contracts.DeliveryContext{
		DeliveryID:     uuid.New().String(),
		UserID:         uuid.New().String(),
		UserEmail:      "dev@acme.dev",
		OrganizationID: uuid.New().String(),
		Event:          catalog.EventReviewFailed,
		Criticality:    enums.CriticalityTransactional,
		Metadata: map[string]any{
			"repoName": "scandrix/core",
		},
	}); err == nil {
		t.Fatal("expected PR review event with strictSplit=true and nil prReviewProvider to error instead of using auth rail")
	}
	if len(authProvider.Sent) != 1 {
		t.Fatalf("expected auth rail untouched when strict PR review delivery fails, got %d", len(authProvider.Sent))
	}
}

func TestWebhookAdapterDeliverWithStatusRedactsInternalMetadataAndCapturesHTTPStatus(t *testing.T) {
	ctx := context.Background()
	var receivedBody string
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		receivedBody = string(b)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer okServer.Close()

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway from receiver", http.StatusBadGateway)
	}))
	defer errServer.Close()

	adapter := channels.NewWebhookChannelAdapterWithOptions("", "", netguard.Options{AllowHTTPLoopback: true})
	status, err := adapter.DeliverWithStatus(ctx, contracts.DeliveryContext{
		DeliveryID:     "del-1",
		OrganizationID: "org-1",
		Event:          catalog.EventReviewCompleted,
		Criticality:    enums.CriticalityTransactional,
		Title:          "Review done",
		Body:           "Completed",
		Category:       "review",
		Metadata: map[string]any{
			"webhookUrl":    okServer.URL,
			"webhookSecret": "whsec_do_not_serialize",
			"prNumber":      17,
		},
	})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("expected HTTP 202 and nil err, got status=%d err=%v", status, err)
	}
	if strings.Contains(receivedBody, "whsec_do_not_serialize") || strings.Contains(receivedBody, "webhookSecret") {
		t.Fatalf("expected webhookSecret redacted from serialized JSON payload, got %s", receivedBody)
	}

	failStatus, failErr := adapter.DeliverWithStatus(ctx, contracts.DeliveryContext{
		DeliveryID:     "del-2",
		OrganizationID: "org-1",
		Event:          catalog.EventReviewCompleted,
		Criticality:    enums.CriticalityTransactional,
		Metadata: map[string]any{
			"webhookUrl":    errServer.URL,
			"webhookSecret": "whsec_secret",
		},
	})
	if failErr == nil || failStatus != http.StatusBadGateway {
		t.Fatalf("expected HTTP 502 error, got status=%d err=%v", failStatus, failErr)
	}
}
