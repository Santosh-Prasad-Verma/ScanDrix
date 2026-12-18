package application

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/entities"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/domain/recipient"
	"github.com/scandrix/backend/pkg/models"
)

// NotificationMessage encapsulates an inbound message ready for fanout and dispatch.
type NotificationMessage struct {
	Event          catalog.Event          `json:"event"`
	Payload        map[string]interface{} `json:"payload"`
	OrganizationID string                 `json:"organizationId"`
	Recipients     []recipient.Recipient  `json:"recipients"`
	CorrelationID  string                 `json:"correlationId"`
}

// ResolvedRecipient contains resolved identity coordinates for a target recipient.
type ResolvedRecipient struct {
	UserID   string
	Email    string
	Role     string
	Channels []enums.Channel
	Directed bool
}

// InAppTemplateResult represents resolved title and body for notification drawer display.
type InAppTemplateResult struct {
	Title  string
	Body   string
	CtaURL string
}

// InAppTemplateResolver provides dynamic in-app title and body resolution.
type InAppTemplateResolver interface {
	ResolveInAppTemplate(event catalog.Event, payload map[string]interface{}) InAppTemplateResult
}

// WorkspaceChannelReader loads workspace-configured alert destinations (Slack, Discord, Teams, Webhook, Email).
type WorkspaceChannelReader interface {
	ListNotificationChannels(ctx context.Context, wsID uuid.UUID) ([]models.NotificationChannel, error)
}

// WorkspaceWebhookSubscriptionStore loads enabled tenant webhook subscriptions
// matching an event key and records immutable delivery attempts.
type WorkspaceWebhookSubscriptionStore interface {
	ListMatchingEnabledWebhookTargets(ctx context.Context, wsID uuid.UUID, eventType string) ([]models.OutboundWebhookTarget, error)
	RecordOutboundWebhookDelivery(ctx context.Context, rec *models.OutboundWebhookDelivery) error
}

type webhookStatusDeliverer interface {
	DeliverWithStatus(ctx context.Context, deliveryCtx contracts.DeliveryContext) (int, error)
}

// NotificationDispatcherService coordinates recipient resolution, channel matrix routing, and adapter dispatch.
type NotificationDispatcherService struct {
	adapters         map[enums.Channel]contracts.ChannelAdapter
	deliveryRepo     contracts.NotificationDeliveryRepository
	routingRuleRepo  contracts.RoutingRuleRepository
	userLookup       UserLookupService
	sseService       *NotificationSseService
	templateResolver InAppTemplateResolver
	wsChannelReader  WorkspaceChannelReader
	wsWebhookStore   WorkspaceWebhookSubscriptionStore
}

// SetWorkspaceChannelReader attaches a repository used to resolve workspace alert webhook/email destinations.
func (d *NotificationDispatcherService) SetWorkspaceChannelReader(reader WorkspaceChannelReader) {
	d.wsChannelReader = reader
	if subStore, ok := reader.(WorkspaceWebhookSubscriptionStore); ok && d.wsWebhookStore == nil {
		d.wsWebhookStore = subStore
	}
}

// SetWebhookSubscriptionStore attaches a repository used to deliver workspace outbound webhook subscriptions.
func (d *NotificationDispatcherService) SetWebhookSubscriptionStore(store WorkspaceWebhookSubscriptionStore) {
	d.wsWebhookStore = store
}

// NewNotificationDispatcherService constructs a fully wired notification dispatcher.
func NewNotificationDispatcherService(
	adapters []contracts.ChannelAdapter,
	deliveryRepo contracts.NotificationDeliveryRepository,
	routingRuleRepo contracts.RoutingRuleRepository,
	userLookup UserLookupService,
	sseService *NotificationSseService,
	templateResolver InAppTemplateResolver,
) *NotificationDispatcherService {
	adapterMap := make(map[enums.Channel]contracts.ChannelAdapter)
	for _, a := range adapters {
		if a != nil && a.Channel().IsActive() {
			adapterMap[a.Channel()] = a
		}
	}

	return &NotificationDispatcherService{
		adapters:         adapterMap,
		deliveryRepo:     deliveryRepo,
		routingRuleRepo:  routingRuleRepo,
		userLookup:       userLookup,
		sseService:       sseService,
		templateResolver: templateResolver,
	}
}

// Dispatch processes a notification envelope across all resolved recipients and channels.
func (d *NotificationDispatcherService) Dispatch(ctx context.Context, msg NotificationMessage) error {
	defaults, exists := catalog.EventDefaultsMap[msg.Event]
	if !exists {
		return fmt.Errorf("unknown notification event: %s", msg.Event)
	}

	orgUUID, err := uuid.Parse(msg.OrganizationID)
	if err != nil {
		return fmt.Errorf("invalid organization id: %w", err)
	}

	// 1. Preload organization routing rules once for O(1) in-memory lookup during fanout
	ruleByKey := make(map[string]*entities.RoutingRule)
	if d.routingRuleRepo != nil {
		rules, err := d.routingRuleRepo.FindByOrganization(ctx, orgUUID)
		if err == nil {
			for _, r := range rules {
				key := fmt.Sprintf("%s:%s", r.Event, r.Role)
				ruleByKey[key] = r
			}
		}
	}

	// 2. Resolve directed recipients and config-driven audience members
	directed, err := d.resolveRecipients(ctx, msg.Recipients, msg.OrganizationID)
	if err != nil {
		return err
	}
	for i := range directed {
		directed[i].Directed = true
	}

	var audience []ResolvedRecipient
	if len(defaults.DefaultRoles) > 0 && d.userLookup != nil {
		members, err := d.userLookup.FindAllOrgMembers(ctx, msg.OrganizationID)
		if err == nil {
			for _, m := range members {
				audience = append(audience, ResolvedRecipient{
					UserID: m.UserID,
					Email:  m.Email,
					Role:   m.Role,
				})
			}
		}
	}

	recipients := d.dedupeRecipients(append(directed, audience...))

	// 3. Dispatch to each resolved recipient
	deliveredEmails := make(map[string]bool)
	for _, rec := range recipients {
		d.dispatchToRecipient(ctx, rec, msg.Event, defaults, msg.Payload, orgUUID, msg.CorrelationID, ruleByKey)
		if rec.Email != "" {
			deliveredEmails[strings.ToLower(strings.TrimSpace(rec.Email))] = true
		}
	}

	// 4. Dispatch to workspace-level configured alert channels (Discord, Slack, Teams, Webhook, Email).
	d.dispatchToWorkspaceChannels(ctx, msg, defaults, orgUUID, deliveredEmails)

	// 5. Dispatch to matching tenant outbound webhook subscriptions with signed HMAC payloads.
	d.dispatchToWorkspaceWebhookSubscriptions(ctx, msg, defaults, orgUUID)

	return nil
}

func (d *NotificationDispatcherService) resolveWorkspacePresentation(
	msg NotificationMessage,
	defaults catalog.EventDefaults,
) (string, string, string) {
	title, body, ctaURL := d.resolveTemplate(msg.Event, msg.Payload, defaults)
	if title == "" {
		title = defaults.Label
	}
	if body == "" {
		if summary, ok := msg.Payload["summary"].(string); ok && summary != "" {
			body = summary
		} else {
			body = defaults.Label
		}
	}
	return title, body, ctaURL
}

func (d *NotificationDispatcherService) dispatchToWorkspaceChannels(
	ctx context.Context,
	msg NotificationMessage,
	defaults catalog.EventDefaults,
	orgUUID uuid.UUID,
	alreadyDeliveredEmails map[string]bool,
) {
	if d.wsChannelReader == nil || orgUUID == uuid.Nil {
		return
	}

	channels, err := d.wsChannelReader.ListNotificationChannels(ctx, orgUUID)
	if err != nil || len(channels) == 0 {
		return
	}

	eventRank := resolveNotificationSeverityRank(msg.Payload, defaults.Criticality)
	title, body, ctaURL := d.resolveWorkspacePresentation(msg, defaults)

	seen := make(map[string]bool)
	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		target := strings.TrimSpace(ch.Target)
		if target == "" {
			continue
		}
		if eventRank < notificationSeverityRank(string(ch.Severity)) {
			continue
		}

		chType := strings.ToUpper(strings.TrimSpace(ch.Type))
		dedupKey := chType + "|" + target
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		if chType == "EMAIL" && alreadyDeliveredEmails[strings.ToLower(target)] {
			continue
		}

		enumCh, metaKey := mapModelChannelType(chType)
		if enumCh == "" {
			continue
		}
		adapter, ok := d.adapters[enumCh]
		if !ok || adapter == nil {
			continue
		}

		meta := make(map[string]interface{}, len(msg.Payload)+2)
		for k, v := range msg.Payload {
			meta[k] = v
		}
		if metaKey != "" {
			meta[metaKey] = target
		}

		deliveryCtx := contracts.DeliveryContext{
			DeliveryID:     uuid.NewString(),
			OrganizationID: msg.OrganizationID,
			Event:          msg.Event,
			Criticality:    defaults.Criticality,
			Title:          title,
			Body:           body,
			CtaURL:         ctaURL,
			Category:       string(defaults.Category),
			Metadata:       meta,
			CorrelationID:  msg.CorrelationID,
		}
		if chType == "EMAIL" {
			deliveryCtx.UserEmail = target
			deliveryCtx.UserRole = string(catalog.RoleOwner)
		}

		if err := adapter.Deliver(ctx, deliveryCtx); err != nil {
			slog.Warn("Workspace notification channel delivery failed",
				"workspace_id", orgUUID.String(),
				"channel_id", ch.ID.String(),
				"channel_type", chType,
				"error", err,
			)
		}
	}
}

func (d *NotificationDispatcherService) dispatchToWorkspaceWebhookSubscriptions(
	ctx context.Context,
	msg NotificationMessage,
	defaults catalog.EventDefaults,
	orgUUID uuid.UUID,
) {
	if d.wsWebhookStore == nil || orgUUID == uuid.Nil {
		return
	}
	adapter, ok := d.adapters[enums.ChannelWebhook]
	if !ok || adapter == nil {
		return
	}

	targets, err := d.wsWebhookStore.ListMatchingEnabledWebhookTargets(ctx, orgUUID, string(msg.Event))
	if err != nil {
		slog.Warn("Failed loading outbound webhook subscriptions",
			"workspace_id", orgUUID.String(),
			"event", string(msg.Event),
			"error", err,
		)
		return
	}
	if len(targets) == 0 {
		return
	}

	title, body, ctaURL := d.resolveWorkspacePresentation(msg, defaults)
	statusDeliverer, hasStatusDeliverer := adapter.(webhookStatusDeliverer)

	for _, target := range targets {
		meta := make(map[string]interface{}, len(msg.Payload)+2)
		for k, v := range msg.Payload {
			meta[k] = v
		}
		meta["webhookUrl"] = target.Subscription.URL
		meta["webhookSecret"] = target.SigningSecret

		deliveryID := uuid.NewString()
		deliveryCtx := contracts.DeliveryContext{
			DeliveryID:     deliveryID,
			OrganizationID: msg.OrganizationID,
			Event:          msg.Event,
			Criticality:    defaults.Criticality,
			Title:          title,
			Body:           body,
			CtaURL:         ctaURL,
			Category:       string(defaults.Category),
			Metadata:       meta,
			CorrelationID:  msg.CorrelationID,
		}

		start := time.Now()
		var httpStatus int
		var deliverErr error
		if hasStatusDeliverer {
			httpStatus, deliverErr = statusDeliverer.DeliverWithStatus(ctx, deliveryCtx)
		} else {
			deliverErr = adapter.Deliver(ctx, deliveryCtx)
			if deliverErr == nil {
				httpStatus = 200
			}
		}
		durationMs := int(time.Since(start).Milliseconds())

		rec := &models.OutboundWebhookDelivery{
			WorkspaceID:    orgUUID,
			SubscriptionID: target.Subscription.ID,
			EventType:      string(msg.Event),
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
			msgText := deliverErr.Error()
			if len(msgText) > 512 {
				msgText = msgText[:512]
			}
			rec.ErrorMessage = &msgText
			slog.Warn("Outbound webhook subscription delivery failed",
				"workspace_id", orgUUID.String(),
				"subscription_id", target.Subscription.ID.String(),
				"event", string(msg.Event),
				"error", deliverErr,
			)
		}

		if recErr := d.wsWebhookStore.RecordOutboundWebhookDelivery(ctx, rec); recErr != nil {
			slog.Warn("Failed recording outbound webhook delivery telemetry",
				"workspace_id", orgUUID.String(),
				"subscription_id", target.Subscription.ID.String(),
				"error", recErr,
			)
		}
	}
}

func mapModelChannelType(chType string) (enums.Channel, string) {
	switch strings.ToUpper(strings.TrimSpace(chType)) {
	case "SLACK":
		return enums.ChannelSlack, "slackWebhookUrl"
	case "DISCORD":
		return enums.ChannelDiscord, "discordWebhookUrl"
	case "TEAMS":
		return enums.ChannelTeams, "teamsWebhookUrl"
	case "WEBHOOK":
		return enums.ChannelWebhook, "webhookUrl"
	case "EMAIL":
		return enums.ChannelEmail, ""
	default:
		return "", ""
	}
}

func notificationSeverityRank(sev string) int {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case "CRITICAL", "BLOCKER":
		return 4
	case "HIGH", "MAJOR":
		return 3
	case "MEDIUM", "MODERATE":
		return 2
	case "LOW", "MINOR":
		return 1
	case "INFO", "":
		return 0
	default:
		return 1
	}
}

func resolveNotificationSeverityRank(payload map[string]interface{}, criticality enums.Criticality) int {
	if payload != nil {
		for _, key := range []string{"highestSeverity", "severity"} {
			if raw, ok := payload[key].(string); ok && strings.TrimSpace(raw) != "" {
				return notificationSeverityRank(raw)
			}
		}
	}
	switch criticality {
	case enums.CriticalityCritical, enums.CriticalitySystem:
		return 4
	case enums.CriticalityTransactional:
		return 2
	case enums.CriticalityInformational:
		return 1
	default:
		return 1
	}
}

func (d *NotificationDispatcherService) dispatchToRecipient(
	ctx context.Context,
	rec ResolvedRecipient,
	event catalog.Event,
	defaults catalog.EventDefaults,
	payload map[string]interface{},
	orgID uuid.UUID,
	correlationID string,
	ruleByKey map[string]*entities.RoutingRule,
) {
	// Resolve active channels
	var enabledChannels []enums.Channel
	if rec.Directed {
		for _, ch := range defaults.DefaultChannels {
			if ch.IsActive() {
				enabledChannels = append(enabledChannels, ch)
			}
		}
	} else {
		enabledChannels = d.resolveEnabledChannels(ruleByKey, string(event), rec.Role, defaults)
	}

	// Apply recipient-specific channel narrowing if declared
	if len(rec.Channels) > 0 {
		allowed := make(map[enums.Channel]bool)
		for _, ch := range rec.Channels {
			allowed[ch] = true
		}
		var filtered []enums.Channel
		for _, ch := range enabledChannels {
			if allowed[ch] {
				filtered = append(filtered, ch)
			}
		}
		enabledChannels = filtered
	}

	title, body, ctaURL := d.resolveTemplate(event, payload, defaults)

	for _, ch := range enabledChannels {
		adapter, hasAdapter := d.adapters[ch]
		if !hasAdapter {
			continue
		}

		// In-app requires a registered user UUID
		if ch == enums.ChannelInApp && rec.UserID == "" {
			continue
		}

		var userUUID *uuid.UUID
		if rec.UserID != "" {
			if parsed, err := uuid.Parse(rec.UserID); err == nil {
				userUUID = &parsed
			}
		}

		del := entities.NewDelivery(
			orgID,
			string(event),
			defaults.Criticality,
			ch,
			title,
			body,
			defaults.Category,
			correlationID,
		)
		del.RecipientUserID = userUUID
		if rec.Email != "" {
			emailCopy := rec.Email
			del.RecipientEmail = &emailCopy
		}
		if rec.Role != "" {
			roleCopy := rec.Role
			del.RecipientRole = &roleCopy
		}
		if ctaURL != "" {
			ctaCopy := ctaURL
			del.CtaURL = &ctaCopy
		}
		del.Metadata = payload

		if d.deliveryRepo != nil {
			if err := d.deliveryRepo.Create(ctx, del); err != nil {
				continue
			}
		}

		deliveryCtx := contracts.DeliveryContext{
			DeliveryID:     del.UUID.String(),
			UserID:         rec.UserID,
			UserEmail:      rec.Email,
			UserRole:       rec.Role,
			OrganizationID: orgID.String(),
			Event:          event,
			Criticality:    defaults.Criticality,
			Title:          title,
			Body:           body,
			CtaURL:         ctaURL,
			Category:       defaults.Category,
			Metadata:       payload,
			CorrelationID:  correlationID,
		}

		if err := adapter.Deliver(ctx, deliveryCtx); err != nil {
			d.handleDeliveryFailure(ctx, del, err, 1, defaults.Criticality)
			continue
		}

		now := time.Now().UTC()
		del.DeliveryStatus = enums.StatusDelivered
		del.DeliveredAt = &now
		if d.deliveryRepo != nil {
			_ = d.deliveryRepo.UpdateStatus(ctx, del.UUID, enums.StatusDelivered, nil)
		}

		if ch == enums.ChannelInApp && d.sseService != nil && rec.UserID != "" {
			d.sseService.PushEvent(rec.UserID, "notification", map[string]interface{}{
				"id":          del.UUID.String(),
				"title":       title,
				"category":    defaults.Category,
				"criticality": defaults.Criticality,
			})
		}
	}
}

// Redeliver re-attempts delivery for a claimed delivery row.
func (d *NotificationDispatcherService) Redeliver(ctx context.Context, del *entities.NotificationDelivery, attemptsSoFar int) error {
	adapter, hasAdapter := d.adapters[del.Channel]
	if !hasAdapter {
		errStr := fmt.Sprintf("No adapter registered for channel: %s", del.Channel)
		if d.deliveryRepo != nil {
			_ = d.deliveryRepo.UpdateStatus(ctx, del.UUID, enums.StatusFailed, &errStr)
		}
		return nil
	}

	userID := ""
	if del.RecipientUserID != nil {
		userID = del.RecipientUserID.String()
	}
	email := ""
	if del.RecipientEmail != nil {
		email = *del.RecipientEmail
	}
	role := "contributor"
	if del.RecipientRole != nil {
		role = *del.RecipientRole
	}
	cta := ""
	if del.CtaURL != nil {
		cta = *del.CtaURL
	}

	deliveryCtx := contracts.DeliveryContext{
		DeliveryID:     del.UUID.String(),
		UserID:         userID,
		UserEmail:      email,
		UserRole:       role,
		OrganizationID: del.OrganizationID.String(),
		Event:          catalog.Event(del.Event),
		Criticality:    del.Criticality,
		Title:          del.Title,
		Body:           del.Body,
		CtaURL:         cta,
		Category:       del.Category,
		Metadata:       del.Metadata,
		CorrelationID:  del.CorrelationID,
	}

	if err := adapter.Deliver(ctx, deliveryCtx); err != nil {
		d.handleDeliveryFailure(ctx, del, err, attemptsSoFar, del.Criticality)
		return err
	}

	now := time.Now().UTC()
	del.DeliveryStatus = enums.StatusDelivered
	del.DeliveredAt = &now
	if d.deliveryRepo != nil {
		_ = d.deliveryRepo.UpdateStatus(ctx, del.UUID, enums.StatusDelivered, nil)
	}

	if del.Channel == enums.ChannelInApp && d.sseService != nil && userID != "" {
		d.sseService.PushEvent(userID, "notification", map[string]interface{}{
			"id":          del.UUID.String(),
			"title":       del.Title,
			"category":    del.Category,
			"criticality": del.Criticality,
		})
	}

	return nil
}

func (d *NotificationDispatcherService) handleDeliveryFailure(
	ctx context.Context,
	del *entities.NotificationDelivery,
	err error,
	attemptsSoFar int,
	criticality enums.Criticality,
) {
	decision := DecideRetry(criticality, attemptsSoFar, time.Now().UTC())
	errMsg := err.Error()

	if decision.ShouldRetry && d.deliveryRepo != nil {
		_ = d.deliveryRepo.ScheduleRetry(ctx, del.UUID, decision.NextAttemptAt, errMsg)
		return
	}

	if d.deliveryRepo != nil {
		_ = d.deliveryRepo.UpdateStatus(ctx, del.UUID, enums.StatusFailed, &errMsg)
	}
}

func (d *NotificationDispatcherService) resolveEnabledChannels(
	ruleByKey map[string]*entities.RoutingRule,
	event string,
	role string,
	defaults catalog.EventDefaults,
) []enums.Channel {
	if defaults.Criticality == enums.CriticalitySystem {
		var active []enums.Channel
		for _, ch := range defaults.DefaultChannels {
			if ch.IsActive() {
				active = append(active, ch)
			}
		}
		return active
	}

	// 1. Specific role rule wins
	if specific, ok := ruleByKey[fmt.Sprintf("%s:%s", event, role)]; ok {
		return d.extractActiveChannels(specific.Channels)
	}

	// 2. Wildcard role rule baseline
	if wildcard, ok := ruleByKey[fmt.Sprintf("%s:%s", event, catalog.RoleWildcard)]; ok {
		return d.extractActiveChannels(wildcard.Channels)
	}

	// 3. Fall back to catalog defaults for default roles
	isDefaultRole := len(defaults.DefaultRoles) == 0
	for _, dr := range defaults.DefaultRoles {
		if dr == role {
			isDefaultRole = true
			break
		}
	}
	if isDefaultRole {
		var active []enums.Channel
		for _, ch := range defaults.DefaultChannels {
			if ch.IsActive() {
				active = append(active, ch)
			}
		}
		return active
	}

	return nil
}

func (d *NotificationDispatcherService) extractActiveChannels(channels map[string]bool) []enums.Channel {
	var active []enums.Channel
	for chStr, enabled := range channels {
		ch := enums.Channel(chStr)
		if enabled && ch.IsActive() {
			active = append(active, ch)
		}
	}
	return active
}

func (d *NotificationDispatcherService) resolveTemplate(
	event catalog.Event,
	payload map[string]interface{},
	defaults catalog.EventDefaults,
) (string, string, string) {
	if d.templateResolver != nil {
		res := d.templateResolver.ResolveInAppTemplate(event, payload)
		if res.Title != "" {
			return res.Title, res.Body, res.CtaURL
		}
	}

	cta := ""
	if raw, ok := payload["ctaUrl"].(string); ok {
		cta = raw
	}
	return defaults.Label, "", cta
}

func (d *NotificationDispatcherService) resolveRecipients(
	ctx context.Context,
	recipients []recipient.Recipient,
	orgID string,
) ([]ResolvedRecipient, error) {
	var resolved []ResolvedRecipient
	for _, r := range recipients {
		switch r.Kind {
		case recipient.KindUser:
			if d.userLookup != nil {
				user, err := d.userLookup.FindUserByID(ctx, r.UserID)
				if err == nil && user != nil {
					resolved = append(resolved, ResolvedRecipient{
						UserID:   user.UserID,
						Email:    user.Email,
						Role:     user.Role,
						Channels: r.Channels,
					})
					continue
				}
			}
			resolved = append(resolved, ResolvedRecipient{
				UserID:   r.UserID,
				Role:     "contributor",
				Channels: r.Channels,
			})

		case recipient.KindEmail:
			if d.userLookup != nil {
				user, err := d.userLookup.FindUserByEmail(ctx, r.Email, orgID)
				if err == nil && user != nil {
					resolved = append(resolved, ResolvedRecipient{
						UserID:   user.UserID,
						Email:    user.Email,
						Role:     user.Role,
						Channels: r.Channels,
					})
					continue
				}
			}
			resolved = append(resolved, ResolvedRecipient{
				Email:    r.Email,
				Role:     "contributor",
				Channels: r.Channels,
			})

		case recipient.KindRole:
			if d.userLookup != nil {
				users, err := d.userLookup.FindUsersByRole(ctx, orgID, r.Role)
				if err == nil {
					for _, u := range users {
						resolved = append(resolved, ResolvedRecipient{
							UserID:   u.UserID,
							Email:    u.Email,
							Role:     u.Role,
							Channels: r.Channels,
						})
					}
				}
			}

		case recipient.KindAllOrgMembers:
			if d.userLookup != nil {
				users, err := d.userLookup.FindAllOrgMembers(ctx, orgID)
				if err == nil {
					for _, u := range users {
						resolved = append(resolved, ResolvedRecipient{
							UserID:   u.UserID,
							Email:    u.Email,
							Role:     u.Role,
							Channels: r.Channels,
						})
					}
				}
			}
		}
	}
	return resolved, nil
}

func (d *NotificationDispatcherService) dedupeRecipients(recipients []ResolvedRecipient) []ResolvedRecipient {
	seen := make(map[string]bool)
	var deduped []ResolvedRecipient
	for _, r := range recipients {
		key := r.UserID
		if key == "" {
			key = "EMAIL:" + r.Email
		}
		if !seen[key] {
			seen[key] = true
			deduped = append(deduped, r)
		}
	}
	return deduped
}
