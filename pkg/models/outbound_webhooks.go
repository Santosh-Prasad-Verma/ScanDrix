package models

import (
	"time"

	"github.com/google/uuid"
)

// OutboundWebhookSupportedEvents lists canonical event keys available for
// workspace outbound webhook subscriptions.
var OutboundWebhookSupportedEvents = []string{
	"*",
	"review.completed",
	"review.failed",
	"review.auto_approved",
	"security.critical_vulnerability",
	"sso.status_changed",
	"compliance.data_export_ready",
	"billing.payment_failed",
	"usage.threshold_warning",
	"integration.disconnected",
	"webhook.test",
}

// OutboundWebhookSubscription represents a tenant-configured HTTPS endpoint
// receiving signed event payloads from ScanDrix.
type OutboundWebhookSubscription struct {
	ID             uuid.UUID  `json:"id" db:"id"`
	WorkspaceID    uuid.UUID  `json:"workspaceId" db:"workspace_id"`
	Name           string     `json:"name" db:"name"`
	URL            string     `json:"url" db:"url"`
	Description    string     `json:"description" db:"description"`
	Events         []string   `json:"events" db:"events"`
	SecretPrefix   string     `json:"secretPrefix" db:"secret_prefix"`
	HasSecret      bool       `json:"hasSecret" db:"-"`
	Enabled        bool       `json:"enabled" db:"enabled"`
	FailureCount   int        `json:"failureCount" db:"failure_count"`
	LastDeliveryAt *time.Time `json:"lastDeliveryAt,omitempty" db:"last_delivery_at"`
	LastStatusCode *int       `json:"lastStatusCode,omitempty" db:"last_status_code"`
	CreatedBy      *uuid.UUID `json:"createdBy,omitempty" db:"created_by"`
	CreatedAt      time.Time  `json:"createdAt" db:"created_at"`
	UpdatedAt      time.Time  `json:"updatedAt" db:"updated_at"`
}

// OutboundWebhookTarget pairs a masked subscription record with its decrypted
// signing secret strictly for backend worker/test delivery.
type OutboundWebhookTarget struct {
	Subscription  OutboundWebhookSubscription `json:"subscription"`
	SigningSecret string                      `json:"-"`
}

// OutboundWebhookDelivery captures one outbound webhook delivery attempt.
type OutboundWebhookDelivery struct {
	ID             uuid.UUID `json:"id" db:"id"`
	WorkspaceID    uuid.UUID `json:"workspaceId" db:"workspace_id"`
	SubscriptionID uuid.UUID `json:"subscriptionId" db:"subscription_id"`
	EventType      string    `json:"eventType" db:"event_type"`
	DeliveryID     string    `json:"deliveryId" db:"delivery_id"`
	Status         string    `json:"status" db:"status"`
	HTTPStatus     *int      `json:"httpStatus,omitempty" db:"http_status"`
	ErrorMessage   *string   `json:"errorMessage,omitempty" db:"error_message"`
	DurationMs     int       `json:"durationMs" db:"duration_ms"`
	AttemptCount   int       `json:"attemptCount" db:"attempt_count"`
	CreatedAt      time.Time `json:"createdAt" db:"created_at"`
}
