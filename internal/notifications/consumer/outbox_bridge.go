package consumer

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/recipient"
	"github.com/scandrix/backend/pkg/models"
)

// TranslateOutboxNotificationEvent maps domain/cron outbox rows into dispatcher envelopes.
// Returns handled=false when the event belongs to a non-notification queue (reviews, billing, etc.).
func TranslateOutboxNotificationEvent(evt models.OutboxRecord) (*application.NotificationMessage, bool, error) {
	if strings.HasPrefix(evt.EventType, "notification.") {
		var msg application.NotificationMessage
		if err := json.Unmarshal(evt.Payload, &msg); err != nil {
			return nil, true, fmt.Errorf("unmarshal notification outbox payload: %w", err)
		}
		if msg.OrganizationID == "" && evt.WorkspaceID != uuid.Nil {
			msg.OrganizationID = evt.WorkspaceID.String()
		}
		if msg.Event == "" {
			msg.Event = catalog.Event(strings.TrimPrefix(evt.EventType, "notification."))
		}
		if msg.CorrelationID == "" && evt.ID != uuid.Nil {
			msg.CorrelationID = evt.ID.String()
		}
		return &msg, true, nil
	}

	var raw map[string]any
	if len(evt.Payload) > 0 {
		_ = json.Unmarshal(evt.Payload, &raw)
	}
	if raw == nil {
		raw = map[string]any{}
	}

	wsID := evt.WorkspaceID.String()
	if evt.WorkspaceID == uuid.Nil {
		if str, _ := raw["workspace_id"].(string); str != "" {
			wsID = str
		}
	}

	switch {
	case strings.HasPrefix(evt.EventType, "spend_limit.alert."):
		level := strings.TrimPrefix(evt.EventType, "spend_limit.alert.")
		catalogEvent := catalog.EventUsageThresholdWarning
		if strings.Contains(level, "100") || strings.Contains(level, "EXCEEDED") {
			catalogEvent = catalog.EventSpendLimitExceededFinal
		} else if strings.Contains(level, "90") || strings.Contains(level, "CRITICAL") {
			catalogEvent = catalog.EventSpendLimitThresholdReached
		}

		payload := map[string]any{
			"organizationName": raw["organization_name"],
			"percentage":       raw["usage_percentage"],
			"spentUsd":         raw["current_spend_usd"],
			"monthlyLimitUsd":  raw["spend_limit_usd"],
			"usedTokens":       raw["total_tokens_used"],
			"unitType":         "Tokens",
			"alertLevel":       level,
		}
		var recs []recipient.Recipient
		if ownerEmail, _ := raw["owner_email"].(string); strings.TrimSpace(ownerEmail) != "" {
			recs = append(recs, recipient.ByEmail(strings.TrimSpace(ownerEmail)))
		}
		return &application.NotificationMessage{
			Event:          catalogEvent,
			OrganizationID: wsID,
			Payload:        payload,
			Recipients:     recs,
			CorrelationID:  evt.ID.String(),
		}, true, nil

	case evt.EventType == "repo.digest.generated":
		return &application.NotificationMessage{
			Event:          catalog.EventRepoReport,
			OrganizationID: wsID,
			Payload: map[string]any{
				"repoName":        raw["namespace"],
				"totalReviews":    raw["total_reviews"],
				"passRate":        raw["pass_rate"],
				"criticalFindings": raw["critical_findings"],
			},
			CorrelationID: evt.ID.String(),
		}, true, nil

	case evt.EventType == "rule.learning.candidate_synthesized":
		ruleDesc, _ := raw["candidate_rule"].(string)
		return &application.NotificationMessage{
			Event:          catalog.EventDrixyRulesGenerated,
			OrganizationID: wsID,
			Payload: map[string]any{
				"repoName": raw["namespace"],
				"rules":    []string{ruleDesc},
			},
			CorrelationID: evt.ID.String(),
		}, true, nil
	}

	return nil, false, nil
}
