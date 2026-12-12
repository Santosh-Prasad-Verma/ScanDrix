package consumer_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/notifications"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/consumer"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/recipient"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
	"github.com/scandrix/backend/pkg/models"
)

type stubConsumerLookup struct {
	owner *application.UserProfileRef
}

func (s *stubConsumerLookup) FindUserByEmail(_ context.Context, email, _ string) (*application.UserProfileRef, error) {
	if s.owner != nil && strings.EqualFold(s.owner.Email, email) {
		return s.owner, nil
	}
	return &application.UserProfileRef{UserID: uuid.NewString(), Email: email, Role: "owner"}, nil
}

func (s *stubConsumerLookup) FindUserByID(_ context.Context, _ string) (*application.UserProfileRef, error) {
	return s.owner, nil
}

func (s *stubConsumerLookup) FindUsersByRole(_ context.Context, _, _ string) ([]*application.UserProfileRef, error) {
	if s.owner == nil {
		return nil, nil
	}
	return []*application.UserProfileRef{s.owner}, nil
}

func (s *stubConsumerLookup) FindAllOrgMembers(_ context.Context, _ string) ([]*application.UserProfileRef, error) {
	return s.FindUsersByRole(context.Background(), "", "")
}

func TestNotificationConsumerBridgesOutboxAndDispatches(t *testing.T) {
	wsID := uuid.New()
	owner := &application.UserProfileRef{
		UserID: uuid.NewString(),
		Email:  "owner@acme.dev",
		Role:   catalog.RoleOwner,
	}
	emailMock := email_providers.NewMemoryEmailProvider()
	engine := notifications.NewEngine(nil, nil, emailMock, &stubConsumerLookup{owner: owner}, nil, notifications.Config{
		WebURL: "https://app.scandrix.dev",
	})
	c := consumer.NewNotificationConsumer(nil, engine.Dispatcher, "notifications.worker.queue")

	// 1. SpendLimitAlertCron 80% warning outbox payload -> translated to UsageThresholdWarning and dispatched
	spendPayload, _ := json.Marshal(map[string]any{
		"workspace_id":      wsID.String(),
		"organization_name": "Acme Labs",
		"owner_email":       "owner@acme.dev",
		"alert_level":       "WARNING_80_PERCENT",
		"spend_limit_usd":   100.0,
		"current_spend_usd": 82.0,
		"usage_percentage":  82.0,
		"total_tokens_used": int64(4100000),
	})
	msg, handled, err := consumer.TranslateOutboxNotificationEvent(models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   "spend_limit.alert.WARNING_80_PERCENT",
		Payload:     spendPayload,
	})
	if err != nil || !handled || msg == nil {
		t.Fatalf("expected spend_limit outbox event to be translated (handled=%v err=%v)", handled, err)
	}
	msgBytes, _ := json.Marshal(msg)
	if err := c.ProcessNotificationBytes(context.Background(), msgBytes); err != nil {
		t.Fatalf("ProcessNotificationBytes failed for spend limit event: %v", err)
	}
	if len(emailMock.Sent) == 0 {
		t.Fatalf("expected EmailProvider to receive dispatched spend limit email")
	}
	if !strings.Contains(emailMock.Sent[0].HTML, "Acme Labs") {
		t.Fatalf("expected organization name in dispatched email HTML")
	}

	// 2. RepoReportCron digest outbox payload -> translated to EventRepoReport
	reportPayload, _ := json.Marshal(map[string]any{
		"workspace_id": wsID.String(),
		"namespace":    "acme/backend",
	})
	reportMsg, reportHandled, err := consumer.TranslateOutboxNotificationEvent(models.OutboxRecord{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		EventType:   "repo.digest.generated",
		Payload:     reportPayload,
	})
	if err != nil || !reportHandled || reportMsg == nil || reportMsg.Event != catalog.EventRepoReport {
		t.Fatalf("expected repo.digest.generated -> EventRepoReport, got %+v handled=%v err=%v", reportMsg, reportHandled, err)
	}

	// 3. Direct NotificationMessage delivery
	directPayload, _ := json.Marshal(application.NotificationMessage{
		Event:          catalog.EventCriticalVulnerability,
		OrganizationID: wsID.String(),
		Recipients:     []recipient.Recipient{recipient.ByEmail("owner@acme.dev")},
		Payload: map[string]any{
			"organizationName": "Acme Labs",
			"repoName":         "acme/auth",
			"title":            "SQL Injection in Login",
			"severity":         "CRITICAL",
			"findingUrl":       "https://app.scandrix.dev/issues/1",
		},
	})
	before := len(emailMock.Sent)
	if err := c.ProcessNotificationBytes(context.Background(), directPayload); err != nil {
		t.Fatalf("ProcessNotificationBytes failed for critical vulnerability event: %v", err)
	}
	if len(emailMock.Sent) <= before {
		t.Fatalf("expected EmailProvider to dispatch critical vulnerability alert email")
	}
}
