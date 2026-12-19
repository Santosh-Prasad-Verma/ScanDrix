package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/channels"
	"github.com/scandrix/backend/pkg/models"
)

const maxWebhookSubscriptionBodyBytes = 16 * 1024

// OutboundWebhookSubscriptionStore persists tenant outbound webhook subscriptions and delivery logs.
type OutboundWebhookSubscriptionStore interface {
	ListOutboundWebhookSubscriptions(ctx context.Context, wsID uuid.UUID) ([]models.OutboundWebhookSubscription, error)
	GetOutboundWebhookSubscription(ctx context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookSubscription, error)
	CreateOutboundWebhookSubscription(ctx context.Context, wsID uuid.UUID, createdBy *uuid.UUID, name, targetURL, description string, events []string) (*models.OutboundWebhookSubscription, string, error)
	UpdateOutboundWebhookSubscription(ctx context.Context, wsID, subID uuid.UUID, name, targetURL, description *string, events []string, enabled *bool) (*models.OutboundWebhookSubscription, error)
	DeleteOutboundWebhookSubscription(ctx context.Context, wsID, subID uuid.UUID) error
	RotateOutboundWebhookSecret(ctx context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookSubscription, string, error)
	GetOutboundWebhookTarget(ctx context.Context, wsID, subID uuid.UUID) (*models.OutboundWebhookTarget, error)
	ListOutboundWebhookDeliveries(ctx context.Context, wsID, subID uuid.UUID, limit, offset int) ([]models.OutboundWebhookDelivery, int, error)
	RecordOutboundWebhookDelivery(ctx context.Context, rec *models.OutboundWebhookDelivery) error
}

// WebhookSubscriptionsController exposes workspace-scoped outbound webhook management
// endpoints including one-time CSPRNG secret issuance, rotation, test pings, and delivery logs.
type WebhookSubscriptionsController struct {
	store          OutboundWebhookSubscriptionStore
	webhookAdapter *channels.WebhookChannelAdapter
	urlValidator   func(string) error
}

// NewWebhookSubscriptionsController constructs a controller enforcing strict external HTTPS SSRF rules.
func NewWebhookSubscriptionsController(store OutboundWebhookSubscriptionStore) *WebhookSubscriptionsController {
	if isNilInterface(store) {
		store = nil
	}
	return &WebhookSubscriptionsController{
		store:          store,
		webhookAdapter: channels.NewWebhookChannelAdapter("", ""),
		urlValidator: func(raw string) error {
			_, err := netguard.ValidateExternalHTTPSURL(raw)
			return err
		},
	}
}

// WithNetguardOptions overrides SSRF URL validation and outbound HTTP transport options
// (intended strictly for loopback HTTP test servers in unit tests).
func (c *WebhookSubscriptionsController) WithNetguardOptions(opts netguard.Options) *WebhookSubscriptionsController {
	c.webhookAdapter = channels.NewWebhookChannelAdapterWithOptions("", "", opts)
	c.urlValidator = func(raw string) error {
		_, err := netguard.Validate(raw, opts)
		return err
	}
	return c
}

// Routes registers outbound webhook subscription routes.
func (c *WebhookSubscriptionsController) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", c.handleListSubscriptions)
	r.Post("/", auth.RoleGuard(models.RoleAdmin, c.handleCreateSubscription))
	r.Patch("/{id}", auth.RoleGuard(models.RoleAdmin, c.handleUpdateSubscription))
	r.Delete("/{id}", auth.RoleGuard(models.RoleAdmin, c.handleDeleteSubscription))
	r.Post("/{id}/rotate-secret", auth.RoleGuard(models.RoleAdmin, c.handleRotateSecret))
	r.Post("/{id}/test", auth.RoleGuard(models.RoleAdmin, c.handleTestSubscription))
	r.Get("/{id}/deliveries", c.handleListDeliveries)
	return r
}

type createWebhookSubscriptionRequest struct {
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	Description string   `json:"description"`
	Events      []string `json:"events"`
}

type updateWebhookSubscriptionRequest struct {
	Name        *string  `json:"name"`
	URL         *string  `json:"url"`
	Description *string  `json:"description"`
	Events      []string `json:"events"`
	Enabled     *bool    `json:"enabled"`
}

func (c *WebhookSubscriptionsController) handleListSubscriptions(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireStoreAndWorkspace(w, r)
	if !ok {
		return
	}
	subs, err := c.store.ListOutboundWebhookSubscriptions(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing outbound webhook subscriptions", err)
		return
	}
	writeWebhookJSON(w, http.StatusOK, map[string]any{
		"subscriptions":   subs,
		"supportedEvents": models.OutboundWebhookSupportedEvents,
		"count":           len(subs),
	})
}

func (c *WebhookSubscriptionsController) handleCreateSubscription(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireStoreAndWorkspace(w, r)
	if !ok {
		return
	}

	var req createWebhookSubscriptionRequest
	if !decodeWebhookJSONBody(w, r, &req) {
		return
	}

	name := strings.TrimSpace(req.Name)
	targetURL := strings.TrimSpace(req.URL)
	description := strings.TrimSpace(req.Description)

	if errMsg := c.validateNameAndDescription(name, description, true); errMsg != "" {
		writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_INPUT", errMsg, nil)
		return
	}
	if err := c.urlValidator(targetURL); err != nil {
		writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_URL", "webhook URL must be a valid public HTTPS endpoint", err)
		return
	}
	events, errMsg := normalizeWebhookEvents(req.Events, true)
	if errMsg != "" {
		writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_EVENT", errMsg, nil)
		return
	}

	var createdBy *uuid.UUID
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil && profile.ID != uuid.Nil {
		idCopy := profile.ID
		createdBy = &idCopy
	}

	sub, signingSecret, err := c.store.CreateOutboundWebhookSubscription(
		r.Context(), wsID, createdBy, name, targetURL, description, events,
	)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating outbound webhook subscription", err)
		return
	}

	c.recordAuditEvent(r, wsID, "webhook_subscription.created", sub.ID.String(), map[string]any{
		"name":         sub.Name,
		"secretPrefix": sub.SecretPrefix,
		"events":       sub.Events,
	})

	writeWebhookJSON(w, http.StatusCreated, map[string]any{
		"subscription":  sub,
		"signingSecret": signingSecret,
	})
}

func (c *WebhookSubscriptionsController) handleUpdateSubscription(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireStoreAndWorkspace(w, r)
	if !ok {
		return
	}
	subID, ok := parseWebhookSubscriptionID(w, r)
	if !ok {
		return
	}

	var req updateWebhookSubscriptionRequest
	if !decodeWebhookJSONBody(w, r, &req) {
		return
	}

	var namePtr, urlPtr, descPtr *string
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if errMsg := c.validateNameAndDescription(trimmed, "", true); errMsg != "" {
			writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_INPUT", errMsg, nil)
			return
		}
		namePtr = &trimmed
	}
	if req.Description != nil {
		trimmed := strings.TrimSpace(*req.Description)
		if errMsg := c.validateNameAndDescription("", trimmed, false); errMsg != "" {
			writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_INPUT", errMsg, nil)
			return
		}
		descPtr = &trimmed
	}
	if req.URL != nil {
		trimmed := strings.TrimSpace(*req.URL)
		if err := c.urlValidator(trimmed); err != nil {
			writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_URL", "webhook URL must be a valid public HTTPS endpoint", err)
			return
		}
		urlPtr = &trimmed
	}

	var events []string
	if req.Events != nil {
		var errMsg string
		events, errMsg = normalizeWebhookEvents(req.Events, true)
		if errMsg != "" {
			writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_EVENT", errMsg, nil)
			return
		}
	}

	updated, err := c.store.UpdateOutboundWebhookSubscription(r.Context(), wsID, subID, namePtr, urlPtr, descPtr, events, req.Enabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONErrorWithCode(w, r, http.StatusNotFound, "WEBHOOK_NOT_FOUND", "outbound webhook subscription not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating outbound webhook subscription", err)
		return
	}

	c.recordAuditEvent(r, wsID, "webhook_subscription.updated", updated.ID.String(), map[string]any{
		"enabled": updated.Enabled,
		"events":  updated.Events,
	})

	writeWebhookJSON(w, http.StatusOK, map[string]any{
		"subscription": updated,
	})
}

func (c *WebhookSubscriptionsController) handleDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireStoreAndWorkspace(w, r)
	if !ok {
		return
	}
	subID, ok := parseWebhookSubscriptionID(w, r)
	if !ok {
		return
	}

	if err := c.store.DeleteOutboundWebhookSubscription(r.Context(), wsID, subID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONErrorWithCode(w, r, http.StatusNotFound, "WEBHOOK_NOT_FOUND", "outbound webhook subscription not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed deleting outbound webhook subscription", err)
		return
	}

	c.recordAuditEvent(r, wsID, "webhook_subscription.deleted", subID.String(), map[string]any{
		"subscriptionId": subID.String(),
	})

	writeWebhookJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      subID,
	})
}

func (c *WebhookSubscriptionsController) handleRotateSecret(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireStoreAndWorkspace(w, r)
	if !ok {
		return
	}
	subID, ok := parseWebhookSubscriptionID(w, r)
	if !ok {
		return
	}

	sub, signingSecret, err := c.store.RotateOutboundWebhookSecret(r.Context(), wsID, subID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONErrorWithCode(w, r, http.StatusNotFound, "WEBHOOK_NOT_FOUND", "outbound webhook subscription not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed rotating webhook signing secret", err)
		return
	}

	c.recordAuditEvent(r, wsID, "webhook_subscription.secret_rotated", sub.ID.String(), map[string]any{
		"secretPrefix": sub.SecretPrefix,
	})

	writeWebhookJSON(w, http.StatusOK, map[string]any{
		"subscription":  sub,
		"signingSecret": signingSecret,
	})
}

func (c *WebhookSubscriptionsController) handleTestSubscription(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireStoreAndWorkspace(w, r)
	if !ok {
		return
	}
	subID, ok := parseWebhookSubscriptionID(w, r)
	if !ok {
		return
	}

	target, err := c.store.GetOutboundWebhookTarget(r.Context(), wsID, subID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONErrorWithCode(w, r, http.StatusNotFound, "WEBHOOK_NOT_FOUND", "outbound webhook subscription not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading webhook subscription target", err)
		return
	}

	if valErr := c.urlValidator(target.Subscription.URL); valErr != nil {
		writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_URL", "webhook URL failed security validation", valErr)
		return
	}

	deliveryID := uuid.NewString()
	dCtx := contracts.DeliveryContext{
		DeliveryID:     deliveryID,
		OrganizationID: wsID.String(),
		Event:          catalog.Event("webhook.test"),
		Criticality:    enums.CriticalityTransactional,
		Title:          "ScanDrix Webhook Connectivity Test",
		Body:           "Your ScanDrix outbound webhook subscription received a signed test event.",
		CtaURL:         "https://app.scandrix.dev/organization/webhooks",
		Category:       "webhook_test",
		Metadata: map[string]any{
			"webhookUrl":       target.Subscription.URL,
			"webhookSecret":    target.SigningSecret,
			"subscriptionId":   target.Subscription.ID.String(),
			"subscriptionName": target.Subscription.Name,
		},
		CorrelationID: "test-" + target.Subscription.ID.String(),
	}

	start := time.Now()
	httpStatus, deliverErr := c.webhookAdapter.DeliverWithStatus(r.Context(), dCtx)
	durationMs := int(time.Since(start).Milliseconds())

	rec := &models.OutboundWebhookDelivery{
		WorkspaceID:    wsID,
		SubscriptionID: target.Subscription.ID,
		EventType:      "webhook.test",
		DeliveryID:     deliveryID,
		Status:         "delivered",
		DurationMs:     durationMs,
		AttemptCount:   1,
	}
	if httpStatus > 0 {
		code := httpStatus
		rec.HTTPStatus = &code
	}
	if deliverErr != nil {
		rec.Status = "failed"
		safeMsg := "upstream webhook delivery failed"
		if httpStatus > 0 {
			safeMsg = deliverErr.Error()
			if len(safeMsg) > 512 {
				safeMsg = safeMsg[:512]
			}
		}
		rec.ErrorMessage = &safeMsg
	}
	_ = c.store.RecordOutboundWebhookDelivery(r.Context(), rec)

	c.recordAuditEvent(r, wsID, "webhook_subscription.tested", target.Subscription.ID.String(), map[string]any{
		"status":     rec.Status,
		"httpStatus": httpStatus,
	})

	if deliverErr != nil {
		writeWebhookJSON(w, http.StatusBadGateway, map[string]any{
			"delivered":  false,
			"deliveryId": deliveryID,
			"httpStatus": httpStatus,
			"durationMs": durationMs,
			"error":      "outbound webhook endpoint failed to acknowledge test delivery",
			"code":       "WEBHOOK_TEST_DELIVERY_FAILED",
		})
		return
	}

	writeWebhookJSON(w, http.StatusOK, map[string]any{
		"delivered":  true,
		"deliveryId": deliveryID,
		"httpStatus": httpStatus,
		"durationMs": durationMs,
	})
}

func (c *WebhookSubscriptionsController) handleListDeliveries(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireStoreAndWorkspace(w, r)
	if !ok {
		return
	}
	subID, ok := parseWebhookSubscriptionID(w, r)
	if !ok {
		return
	}
	if _, err := c.store.GetOutboundWebhookSubscription(r.Context(), wsID, subID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONErrorWithCode(w, r, http.StatusNotFound, "WEBHOOK_NOT_FOUND", "outbound webhook subscription not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed verifying webhook subscription", err)
		return
	}

	pag := ParsePagination(r, PaginationOptions{DefaultLimit: 25, MaxLimit: 100})
	items, total, err := c.store.ListOutboundWebhookDeliveries(r.Context(), wsID, subID, pag.Limit, pag.Offset)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing outbound webhook deliveries", err)
		return
	}
	writeWebhookJSON(w, http.StatusOK, BuildPaginatedEnvelope(items, total, pag.Page, pag.Limit))
}

func (c *WebhookSubscriptionsController) requireStoreAndWorkspace(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", err)
		return uuid.Nil, false
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "webhook subscription store unavailable", nil)
		return uuid.Nil, false
	}
	return wsID, true
}

func parseWebhookSubscriptionID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil || id == uuid.Nil {
		writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_WEBHOOK_ID", "invalid webhook subscription id", err)
		return uuid.Nil, false
	}
	return id, true
}

func decodeWebhookJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookSubscriptionBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		writeJSONErrorWithCode(w, r, http.StatusBadRequest, "INVALID_JSON_BODY", "invalid request body", err)
		return false
	}
	return true
}

func (c *WebhookSubscriptionsController) validateNameAndDescription(name, description string, checkName bool) string {
	if checkName {
		if len(name) == 0 || len(name) > 80 {
			return "webhook name must be between 1 and 80 characters"
		}
	}
	if len(description) > 280 {
		return "webhook description must be 280 characters or fewer"
	}
	return ""
}

func normalizeWebhookEvents(raw []string, requireNonEmpty bool) ([]string, string) {
	allowed := make(map[string]struct{}, len(models.OutboundWebhookSupportedEvents))
	for _, ev := range models.OutboundWebhookSupportedEvents {
		allowed[ev] = struct{}{}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, ok := allowed[trimmed]; !ok {
			return nil, "unsupported webhook event: " + trimmed
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if requireNonEmpty && len(out) == 0 {
		return nil, "at least one valid webhook event is required"
	}
	if len(out) > 32 {
		return nil, "maximum of 32 events per subscription exceeded"
	}
	return out, ""
}

func (c *WebhookSubscriptionsController) recordAuditEvent(r *http.Request, wsID uuid.UUID, action, targetID string, meta map[string]any) {
	auditLogger, ok := c.store.(interface {
		InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
	})
	if !ok || auditLogger == nil {
		return
	}
	var actorID, actorEmail string
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actorID = profile.ID.String()
		actorEmail = profile.Email
	}
	metaBytes, _ := json.Marshal(meta)
	_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, action, "outbound_webhook_subscription", targetID, metaBytes)
}

func writeWebhookJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
