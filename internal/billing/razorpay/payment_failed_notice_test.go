package razorpay

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
)

type stubFailureMetadataReader struct {
	ws    *models.Workspace
	lic   *models.OrganizationLicense
	email string
	name  string
}

func (s *stubFailureMetadataReader) GetWorkspaceByID(_ context.Context, _ uuid.UUID) (*models.Workspace, error) {
	return s.ws, nil
}

func (s *stubFailureMetadataReader) GetActiveLicense(_ context.Context, _ uuid.UUID) (*models.OrganizationLicense, error) {
	return s.lic, nil
}

func (s *stubFailureMetadataReader) GetWorkspaceOwner(_ context.Context, _ uuid.UUID) (string, string, error) {
	return s.email, s.name, nil
}

func TestResolvePaymentFailedNoticeUsesWorkspaceAndTransactionMetadata(t *testing.T) {
	wsID := uuid.New()
	reader := &stubFailureMetadataReader{
		ws:    &models.Workspace{ID: wsID, Name: "Acme Security Lab"},
		lic:   &models.OrganizationLicense{WorkspaceID: wsID, OrganizationName: "Acme Security Lab", PlanTier: "TEAM"},
		email: "billing-owner@acme.dev",
		name:  "Priya Nair",
	}
	tx := &models.BillingTransaction{
		WorkspaceID: wsID,
		OrderID:     "order_fail_9001",
		PlanTier:    "ENTERPRISE",
	}
	var ev WebhookEvent
	ev.Payload.Payment.Entity.ErrorDescription = "Insufficient funds on corporate card"

	notice := resolvePaymentFailedNotice(context.Background(), reader, wsID, tx, ev, "https://app.scandrix.dev")

	assert.Equal(t, "billing-owner@acme.dev", notice.RecipientEmail)
	assert.Equal(t, "Priya Nair", notice.RecipientName)
	assert.Equal(t, "Acme Security Lab", notice.OrgName)
	assert.Equal(t, "ENTERPRISE", notice.PlanTier)
	assert.Equal(t, "Insufficient funds on corporate card", notice.FailureReason)
	assert.Equal(t, "https://app.scandrix.dev/billing", notice.RetryURL)
	assert.NotEqual(t, "Workspace", notice.OrgName)
	assert.NotEqual(t, "Pro Team", notice.PlanTier)
}
