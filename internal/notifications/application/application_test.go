package application_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/domain/recipient"
	"github.com/scandrix/backend/internal/notifications/infrastructure/repositories"
	"github.com/scandrix/backend/pkg/models"
)

type dummyChannelAdapter struct {
	channel   enums.Channel
	delivered []contracts.DeliveryContext
}

func (d *dummyChannelAdapter) Channel() enums.Channel {
	return d.channel
}

func (d *dummyChannelAdapter) Deliver(ctx context.Context, deliveryCtx contracts.DeliveryContext) error {
	d.delivered = append(d.delivered, deliveryCtx)
	return nil
}

type dummyUserLookup struct{}

func (d *dummyUserLookup) FindUserByEmail(ctx context.Context, email string, orgID string) (*application.UserProfileRef, error) {
	return &application.UserProfileRef{UserID: uuid.New().String(), Email: email, Role: catalog.RoleContributor}, nil
}
func (d *dummyUserLookup) FindUserByID(ctx context.Context, userID string) (*application.UserProfileRef, error) {
	return &application.UserProfileRef{UserID: userID, Email: "user@scandrix.dev", Role: catalog.RoleContributor}, nil
}
func (d *dummyUserLookup) FindUsersByRole(ctx context.Context, orgID string, role string) ([]*application.UserProfileRef, error) {
	return []*application.UserProfileRef{{UserID: uuid.New().String(), Email: "admin@scandrix.dev", Role: role}}, nil
}
func (d *dummyUserLookup) FindAllOrgMembers(ctx context.Context, orgID string) ([]*application.UserProfileRef, error) {
	return []*application.UserProfileRef{
		{UserID: uuid.New().String(), Email: "dev@scandrix.dev", Role: catalog.RoleContributor},
		{UserID: uuid.New().String(), Email: "owner@scandrix.dev", Role: catalog.RoleOwner},
	}, nil
}

func TestDispatcherMultiChannelExecution(t *testing.T) {
	ctx := context.Background()
	delRepo := repositories.NewMemoryDeliveryRepository()
	ruleRepo := repositories.NewMemoryRoutingRuleRepository()
	lookup := &dummyUserLookup{}
	sse := application.NewNotificationSseService()

	slackAd := &dummyChannelAdapter{channel: enums.ChannelSlack}
	emailAd := &dummyChannelAdapter{channel: enums.ChannelEmail}
	inAppAd := &dummyChannelAdapter{channel: enums.ChannelInApp}
	discordAd := &dummyChannelAdapter{channel: enums.ChannelDiscord}
	webhookAd := &dummyChannelAdapter{channel: enums.ChannelWebhook}

	adapters := []contracts.ChannelAdapter{slackAd, emailAd, inAppAd, discordAd, webhookAd}

	dispatcher := application.NewNotificationDispatcherService(
		adapters,
		delRepo,
		ruleRepo,
		lookup,
		sse,
		nil,
	)

	orgID := uuid.New().String()
	userID := uuid.New().String()

	msg := application.NotificationMessage{
		Event: catalog.EventReviewAutoApproved,
		Payload: map[string]interface{}{
			"repoName": "scandrix/engine",
			"prUrl":    "https://github.com/scandrix/engine/pull/1",
		},
		OrganizationID: orgID,
		Recipients: []recipient.Recipient{
			recipient.ByUser(userID),
		},
		CorrelationID: "test-corr-abc",
	}

	err := dispatcher.Dispatch(ctx, msg)
	if err != nil {
		t.Fatalf("dispatch failed: %v", err)
	}

	// Email and In-App are default channels for EventReviewAutoApproved
	if len(emailAd.delivered) != 1 {
		t.Fatalf("expected 1 email delivery, got %d", len(emailAd.delivered))
	}
	if len(inAppAd.delivered) != 1 {
		t.Fatalf("expected 1 in-app delivery, got %d", len(inAppAd.delivered))
	}
}

func TestSSEServiceSubscriptionAndPush(t *testing.T) {
	sse := application.NewNotificationSseService()
	userID := uuid.New().String()
	ch := make(chan []byte, 10)

	sse.AddConnection(userID, ch)

	sse.PushEvent(userID, "notification", map[string]interface{}{
		"title": "Rule Synced",
	})

	select {
	case msg := <-ch:
		msgStr := string(msg)
		if !strings.Contains(msgStr, "event: notification") || !strings.Contains(msgStr, "Rule Synced") {
			t.Fatalf("unexpected SSE packet: %s", msgStr)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for SSE push")
	}

	sse.RemoveConnection(userID, ch)
}

type stubWorkspaceChannelReader struct {
	channels []models.NotificationChannel
}

func (s *stubWorkspaceChannelReader) ListNotificationChannels(_ context.Context, _ uuid.UUID) ([]models.NotificationChannel, error) {
	return s.channels, nil
}

func TestDispatcherWorkspaceChannelsDispatch(t *testing.T) {
	ctx := context.Background()
	delRepo := repositories.NewMemoryDeliveryRepository()
	ruleRepo := repositories.NewMemoryRoutingRuleRepository()
	sse := application.NewNotificationSseService()

	slackAd := &dummyChannelAdapter{channel: enums.ChannelSlack}
	discordAd := &dummyChannelAdapter{channel: enums.ChannelDiscord}
	teamsAd := &dummyChannelAdapter{channel: enums.ChannelTeams}
	emailAd := &dummyChannelAdapter{channel: enums.ChannelEmail}
	webhookAd := &dummyChannelAdapter{channel: enums.ChannelWebhook}

	dispatcher := application.NewNotificationDispatcherService(
		[]contracts.ChannelAdapter{slackAd, discordAd, teamsAd, emailAd, webhookAd},
		delRepo,
		ruleRepo,
		&dummyUserLookup{},
		sse,
		nil,
	)

	orgID := uuid.New()
	dispatcher.SetWorkspaceChannelReader(&stubWorkspaceChannelReader{
		channels: []models.NotificationChannel{
			{ID: uuid.New(), WorkspaceID: orgID, Type: "DISCORD", Target: "https://discord.com/api/webhooks/1/a", Severity: models.SeverityHigh, Enabled: true},
			{ID: uuid.New(), WorkspaceID: orgID, Type: "SLACK", Target: "https://hooks.slack.com/services/T/B/X", Severity: models.SeverityCritical, Enabled: true},
			{ID: uuid.New(), WorkspaceID: orgID, Type: "TEAMS", Target: "https://example.webhook.office.com/webhookb2/abc", Severity: models.SeverityMedium, Enabled: true},
			{ID: uuid.New(), WorkspaceID: orgID, Type: "EMAIL", Target: "secops@example.com", Severity: models.SeverityLow, Enabled: true},
			{ID: uuid.New(), WorkspaceID: orgID, Type: "WEBHOOK", Target: "https://hooks.example.com/disabled", Severity: models.SeverityLow, Enabled: false},
		},
	})

	err := dispatcher.Dispatch(ctx, application.NotificationMessage{
		Event: catalog.EventReviewCompleted,
		Payload: map[string]interface{}{
			"repoName":        "acme/api",
			"prUrl":           "https://github.com/acme/api/pull/42",
			"highestSeverity": "HIGH",
			"summary":         "2 HIGH findings detected",
		},
		OrganizationID: orgID.String(),
		Recipients:     nil,
		CorrelationID:  "corr-ws-1",
	})
	if err != nil {
		t.Fatalf("dispatch failed: %v", err)
	}

	if len(discordAd.delivered) != 1 || discordAd.delivered[0].Metadata["discordWebhookUrl"] != "https://discord.com/api/webhooks/1/a" {
		t.Fatalf("expected 1 discord delivery with channel URL, got %+v", discordAd.delivered)
	}
	if len(slackAd.delivered) != 0 {
		t.Fatalf("expected CRITICAL slack channel not to fire on HIGH event, got %d", len(slackAd.delivered))
	}
	if len(teamsAd.delivered) != 1 || teamsAd.delivered[0].Metadata["teamsWebhookUrl"] != "https://example.webhook.office.com/webhookb2/abc" {
		t.Fatalf("expected 1 teams delivery with channel URL, got %+v", teamsAd.delivered)
	}
	if len(emailAd.delivered) != 1 || emailAd.delivered[0].UserEmail != "secops@example.com" {
		t.Fatalf("expected 1 workspace email delivery to secops@example.com, got %+v", emailAd.delivered)
	}
	if len(webhookAd.delivered) != 0 {
		t.Fatalf("expected disabled webhook channel not to fire, got %d", len(webhookAd.delivered))
	}

	// Regression check: findings using MAJOR (domain severity) must satisfy HIGH channel thresholds.
	majorOrg := uuid.New()
	discordMajor := &dummyChannelAdapter{channel: enums.ChannelDiscord}
	majorDisp := application.NewNotificationDispatcherService(
		[]contracts.ChannelAdapter{discordMajor},
		delRepo,
		ruleRepo,
		nil,
		sse,
		nil,
	)
	majorDisp.SetWorkspaceChannelReader(&stubWorkspaceChannelReader{
		channels: []models.NotificationChannel{
			{ID: uuid.New(), WorkspaceID: majorOrg, Type: "DISCORD", Target: "https://discord.com/api/webhooks/2/b", Severity: models.SeverityHigh, Enabled: true},
		},
	})
	if err := majorDisp.Dispatch(ctx, application.NotificationMessage{
		Event:          catalog.EventReviewCompleted,
		Payload:        map[string]interface{}{"highestSeverity": "MAJOR"},
		OrganizationID: majorOrg.String(),
		CorrelationID:  "corr-ws-major",
	}); err != nil {
		t.Fatalf("dispatch with MAJOR failed: %v", err)
	}
	if len(discordMajor.delivered) != 1 {
		t.Fatalf("expected MAJOR event to trigger HIGH Discord channel, got %d deliveries", len(discordMajor.delivered))
	}
}

type stubWebhookSubscriptionStore struct {
	targets  []models.OutboundWebhookTarget
	recorded []*models.OutboundWebhookDelivery
}

func (s *stubWebhookSubscriptionStore) ListMatchingEnabledWebhookTargets(_ context.Context, _ uuid.UUID, _ string) ([]models.OutboundWebhookTarget, error) {
	return s.targets, nil
}

func (s *stubWebhookSubscriptionStore) RecordOutboundWebhookDelivery(_ context.Context, rec *models.OutboundWebhookDelivery) error {
	s.recorded = append(s.recorded, rec)
	return nil
}

type statusWebhookAdapter struct {
	delivered  []contracts.DeliveryContext
	failForURL string
}

func (a *statusWebhookAdapter) Channel() enums.Channel { return enums.ChannelWebhook }

func (a *statusWebhookAdapter) Deliver(ctx context.Context, d contracts.DeliveryContext) error {
	_, err := a.DeliverWithStatus(ctx, d)
	return err
}

func (a *statusWebhookAdapter) DeliverWithStatus(_ context.Context, d contracts.DeliveryContext) (int, error) {
	a.delivered = append(a.delivered, d)
	if u, _ := d.Metadata["webhookUrl"].(string); u == a.failForURL {
		return 503, context.DeadlineExceeded
	}
	return 202, nil
}

func TestDispatcherOutboundWebhookSubscriptionsDispatch(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	okSubID := uuid.New()
	failSubID := uuid.New()

	webhookAd := &statusWebhookAdapter{failForURL: "https://hooks.example.com/down"}
	store := &stubWebhookSubscriptionStore{
		targets: []models.OutboundWebhookTarget{
			{
				Subscription:  models.OutboundWebhookSubscription{ID: okSubID, WorkspaceID: orgID, URL: "https://hooks.example.com/ok"},
				SigningSecret: "whsec_ok",
			},
			{
				Subscription:  models.OutboundWebhookSubscription{ID: failSubID, WorkspaceID: orgID, URL: "https://hooks.example.com/down"},
				SigningSecret: "whsec_fail",
			},
		},
	}

	disp := application.NewNotificationDispatcherService(
		[]contracts.ChannelAdapter{webhookAd},
		repositories.NewMemoryDeliveryRepository(),
		repositories.NewMemoryRoutingRuleRepository(),
		nil,
		application.NewNotificationSseService(),
		nil,
	)
	disp.SetWebhookSubscriptionStore(store)

	if err := disp.Dispatch(ctx, application.NotificationMessage{
		Event:          catalog.EventReviewCompleted,
		Payload:        map[string]interface{}{"repoName": "acme/core", "summary": "All good"},
		OrganizationID: orgID.String(),
		CorrelationID:  "corr-sub-1",
	}); err != nil {
		t.Fatalf("dispatch failed: %v", err)
	}

	if len(webhookAd.delivered) != 2 {
		t.Fatalf("expected 2 webhook adapter calls, got %d", len(webhookAd.delivered))
	}
	if webhookAd.delivered[0].Metadata["webhookSecret"] != "whsec_ok" {
		t.Fatalf("expected signing secret injected for first target")
	}
	if len(store.recorded) != 2 {
		t.Fatalf("expected 2 recorded delivery logs, got %d", len(store.recorded))
	}
	if store.recorded[0].Status != "delivered" || store.recorded[0].HTTPStatus == nil || *store.recorded[0].HTTPStatus != 202 {
		t.Fatalf("unexpected success delivery log: %+v", store.recorded[0])
	}
	if store.recorded[1].Status != "failed" || store.recorded[1].HTTPStatus == nil || *store.recorded[1].HTTPStatus != 503 || store.recorded[1].ErrorMessage == nil {
		t.Fatalf("unexpected failed delivery log: %+v", store.recorded[1])
	}
}
