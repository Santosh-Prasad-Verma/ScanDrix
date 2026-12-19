package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/netguard"
	notifapp "github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/domain/catalog"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/channels"
	"github.com/scandrix/backend/pkg/models"
)

// NotificationRepository defines the data access contract for notification channels (Clean Architecture).
type NotificationRepository interface {
	ListNotificationChannels(ctx context.Context, wsID uuid.UUID) ([]models.NotificationChannel, error)
	CreateNotificationChannel(ctx context.Context, wsID uuid.UUID, chType, target string, severity models.FindingSeverity) (*models.NotificationChannel, error)
}

// NotificationChannelManager is optionally implemented by repositories that support updating and deleting channels.
type NotificationChannelManager interface {
	UpdateNotificationChannel(ctx context.Context, wsID, channelID uuid.UUID, target string, severity models.FindingSeverity, enabled *bool) (*models.NotificationChannel, error)
	DeleteNotificationChannel(ctx context.Context, wsID, channelID uuid.UUID) error
}

type notificationRawEmailSender interface {
	SendRawHTML(ctx context.Context, recipientEmail, subject, htmlBody, plainBody, category string) error
}

// NotificationController manages channel alert destinations, in-app inbox, and notification routing policies.
type NotificationController struct {
	repo       NotificationRepository
	db         *database.Repository
	mailer     notificationRawEmailSender
	routingSvc *notifapp.RoutingRuleService
	sseSvc     *notifapp.NotificationSseService
}

// NewNotificationController initializes the notification controller with repository dependency.
func NewNotificationController(repo NotificationRepository) *NotificationController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &NotificationController{
		repo:       repo,
		routingSvc: notifapp.NewRoutingRuleService(nil),
		sseSvc:     notifapp.NewNotificationSseService(),
	}
}

// WithDatabase attaches the database repository for in-app notification inbox & routing rule persistence.
func (c *NotificationController) WithDatabase(db *database.Repository) *NotificationController {
	if c != nil {
		c.db = db
	}
	return c
}

// WithRedis attaches Redis Pub/Sub to SSE notification delivery so worker events reach connected API pods.
func (c *NotificationController) WithRedis(rdb *redis.Client) *NotificationController {
	if c != nil && c.sseSvc != nil && rdb != nil {
		c.sseSvc.AttachRedis(context.Background(), rdb)
	}
	return c
}

// WithMailer attaches a transactional email sender for testing EMAIL alert channels.
func (c *NotificationController) WithMailer(sender any) *NotificationController {
	if c == nil || isNilInterface(sender) {
		return c
	}
	if s, ok := sender.(notificationRawEmailSender); ok {
		c.mailer = s
	}
	return c
}

// Routes mounts notification endpoints.
func (c *NotificationController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", c.handleListNotifications)
	r.Get("/unread-count", c.handleUnreadCount)
	r.Get("/stream", c.handleStream)
	r.Patch("/{id}/read", c.handleMarkRead)
	r.Post("/mark-all-read", c.handleMarkAllRead)
	r.Get("/config", c.handleGetConfig)
	r.Get("/routing-rules", c.handleListRoutingRules)
	r.Put("/routing-rules", c.handleUpsertRoutingRule)
	r.Post("/routing-rules/reset", c.handleResetRoutingRules)

	r.Get("/channels", c.handleListChannels)
	r.Post("/channels", c.handleCreateChannel)
	r.Patch("/channels/{id}", c.handleUpdateChannel)
	r.Delete("/channels/{id}", c.handleDeleteChannel)
	r.Post("/channels/{id}/test", c.handleTestChannel)

	return r
}

func (c *NotificationController) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	profile, _ := auth.AccountProfileFromContext(r.Context())
	var userID uuid.UUID
	if profile != nil {
		userID = profile.ID
	}
	page, limit := 1, 20
	if raw := r.URL.Query().Get("page"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 {
			page = n
		}
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 && n <= 100 {
			limit = n
		}
	}
	unreadOnly := r.URL.Query().Get("unreadOnly") == "true"

	if c.db == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "total": 0, "page": page, "limit": limit})
		return
	}
	items, total, qErr := c.db.ListInAppNotifications(r.Context(), wsID, userID, page, limit, unreadOnly)
	if qErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing notifications", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data":  items,
		"total": total,
		"page":  page,
		"limit": limit,
	})
}

func (c *NotificationController) handleUnreadCount(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	profile, _ := auth.AccountProfileFromContext(r.Context())
	var userID uuid.UUID
	if profile != nil {
		userID = profile.ID
	}
	count := 0
	if c.db != nil {
		if n, qErr := c.db.CountUnreadNotifications(r.Context(), wsID, userID); qErr == nil {
			count = n
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"count": count})
}

func (c *NotificationController) handleStream(w http.ResponseWriter, r *http.Request) {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	userKey := "workspace"
	if ok && profile != nil {
		userKey = profile.ID.String()
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, canFlush := w.(http.Flusher)

	ch := make(chan []byte, 16)
	c.sseSvc.AddConnection(userKey, ch)
	defer c.sseSvc.RemoveConnection(userKey, ch)

	if _, err := fmt.Fprintf(w, "event: connected\ndata: {\"ok\":true}\n\n"); err != nil {
		return
	}
	if canFlush {
		flusher.Flush()
	}

	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			if _, err := w.Write(msg); err != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		case <-ticker.C:
			if _, err := fmt.Fprintf(w, ": keepalive\n\n"); err != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
	}
}

func (c *NotificationController) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	notifID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid notification id", nil)
		return
	}
	profile, _ := auth.AccountProfileFromContext(r.Context())
	var userID uuid.UUID
	if profile != nil {
		userID = profile.ID
	}
	if c.db != nil {
		_ = c.db.MarkInAppNotificationRead(r.Context(), wsID, userID, notifID)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (c *NotificationController) handleMarkAllRead(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	profile, _ := auth.AccountProfileFromContext(r.Context())
	var userID uuid.UUID
	if profile != nil {
		userID = profile.ID
	}
	if c.db != nil {
		_ = c.db.MarkAllInAppNotificationsRead(r.Context(), wsID, userID)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (c *NotificationController) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(c.routingSvc.GetConfig())
}

func (c *NotificationController) handleListRoutingRules(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.db == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]any{})
		return
	}
	rules, qErr := c.db.ListNotificationRoutingRules(r.Context(), wsID)
	if qErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing routing rules", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rules)
}

func (c *NotificationController) handleUpsertRoutingRule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		notifapp.UpsertRuleDto
		Rules []notifapp.UpsertRuleDto `json:"rules"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	rulesToApply := req.Rules
	if len(rulesToApply) == 0 && (strings.TrimSpace(req.Event) != "" || strings.TrimSpace(req.Role) != "") {
		rulesToApply = []notifapp.UpsertRuleDto{req.UpsertRuleDto}
	}
	if len(rulesToApply) == 0 {
		writeJSONError(w, r, http.StatusBadRequest, "at least one routing rule with event and role is required", nil)
		return
	}
	for _, rule := range rulesToApply {
		if strings.TrimSpace(rule.Event) == "" || strings.TrimSpace(rule.Role) == "" {
			writeJSONError(w, r, http.StatusBadRequest, "each routing rule requires event and role", nil)
			return
		}
	}

	if c.db != nil {
		for _, rule := range rulesToApply {
			if err := c.db.UpsertNotificationRoutingRule(r.Context(), wsID, rule.Event, rule.Role, rule.Channels, rule.Delete); err != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "failed saving routing rule", nil)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (c *NotificationController) handleResetRoutingRules(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.db != nil {
		_ = c.db.ResetNotificationRoutingRules(r.Context(), wsID)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (c *NotificationController) handleListChannels(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var channels []models.NotificationChannel
	if c.repo != nil {
		var err error
		channels, err = c.repo.ListNotificationChannels(r.Context(), wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed listing notification channels", nil)
			return
		}
	}

	res := make([]dtos.NotificationChannelDTO, 0, len(channels))
	for _, ch := range channels {
		res = append(res, dtos.NotificationChannelDTO{
			ID:       ch.ID,
			Type:     ch.Type,
			Target:   ch.Target,
			Severity: ch.Severity,
			Enabled:  ch.Enabled,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *NotificationController) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	var req dtos.NotificationChannelDTO
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&req); err != nil || strings.TrimSpace(req.Target) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "target url/email is required", nil)
		return
	}

	if req.Severity == "" {
		req.Severity = models.SeverityHigh
	}
	if req.Type == "" {
		req.Type = "WEBHOOK"
	}
	upperType, cleanTarget, cleanSeverity, valErr := normalizeAndValidateNotificationChannel(req.Type, req.Target, string(req.Severity), true)
	if valErr != nil {
		writeNotificationJSONError(w, http.StatusBadRequest, valErr.Error())
		return
	}

	ch, err := c.repo.CreateNotificationChannel(r.Context(), wsID, upperType, cleanTarget, cleanSeverity)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating notification channel", nil)
		return
	}

	req.ID = ch.ID
	req.Type = ch.Type
	req.Target = ch.Target
	req.Severity = ch.Severity
	req.Enabled = ch.Enabled

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(req)
}

func (c *NotificationController) channelManager() NotificationChannelManager {
	if c == nil {
		return nil
	}
	if mgr, ok := c.repo.(NotificationChannelManager); ok && mgr != nil {
		return mgr
	}
	if c.db != nil {
		return c.db
	}
	return nil
}

func (c *NotificationController) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeNotificationJSONError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}
	chID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil || chID == uuid.Nil {
		writeNotificationJSONError(w, http.StatusBadRequest, "invalid channel id")
		return
	}
	mgr := c.channelManager()
	if mgr == nil {
		writeNotificationJSONError(w, http.StatusServiceUnavailable, "database service unavailable")
		return
	}

	var req struct {
		Type     string `json:"type"`
		Target   string `json:"target"`
		Severity string `json:"severity_filter"`
		Enabled  *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&req); err != nil {
		writeNotificationJSONError(w, http.StatusBadRequest, "invalid channel update payload")
		return
	}

	channelsList, err := c.repo.ListNotificationChannels(r.Context(), wsID)
	if err != nil {
		writeNotificationJSONError(w, http.StatusInternalServerError, "failed loading notification channels")
		return
	}
	var existing *models.NotificationChannel
	for i := range channelsList {
		if channelsList[i].ID == chID {
			existing = &channelsList[i]
			break
		}
	}
	if existing == nil {
		writeNotificationJSONError(w, http.StatusNotFound, "notification channel not found")
		return
	}

	chType := existing.Type
	if strings.TrimSpace(req.Type) != "" {
		chType = req.Type
	}
	target := strings.TrimSpace(req.Target)
	sev := string(existing.Severity)
	if strings.TrimSpace(req.Severity) != "" {
		sev = req.Severity
	}

	_, cleanTarget, cleanSeverity, valErr := normalizeAndValidateNotificationChannel(chType, target, sev, target != "")
	if valErr != nil {
		writeNotificationJSONError(w, http.StatusBadRequest, valErr.Error())
		return
	}

	updated, err := mgr.UpdateNotificationChannel(r.Context(), wsID, chID, cleanTarget, cleanSeverity, req.Enabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeNotificationJSONError(w, http.StatusNotFound, "notification channel not found")
			return
		}
		writeNotificationJSONError(w, http.StatusInternalServerError, "failed updating notification channel")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.NotificationChannelDTO{
		ID:       updated.ID,
		Type:     updated.Type,
		Target:   updated.Target,
		Severity: updated.Severity,
		Enabled:  updated.Enabled,
	})
}

func (c *NotificationController) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeNotificationJSONError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}
	chID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil || chID == uuid.Nil {
		writeNotificationJSONError(w, http.StatusBadRequest, "invalid channel id")
		return
	}
	mgr := c.channelManager()
	if mgr == nil {
		writeNotificationJSONError(w, http.StatusServiceUnavailable, "database service unavailable")
		return
	}

	if err := mgr.DeleteNotificationChannel(r.Context(), wsID, chID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeNotificationJSONError(w, http.StatusNotFound, "notification channel not found")
			return
		}
		writeNotificationJSONError(w, http.StatusInternalServerError, "failed deleting notification channel")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "id": chID.String()})
}

func (c *NotificationController) handleTestChannel(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeNotificationJSONError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}
	chID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil || chID == uuid.Nil {
		writeNotificationJSONError(w, http.StatusBadRequest, "invalid channel id")
		return
	}
	if c.repo == nil {
		writeNotificationJSONError(w, http.StatusServiceUnavailable, "database service unavailable")
		return
	}

	channelsList, err := c.repo.ListNotificationChannels(r.Context(), wsID)
	if err != nil {
		writeNotificationJSONError(w, http.StatusInternalServerError, "failed loading notification channels")
		return
	}
	var targetChannel *models.NotificationChannel
	for i := range channelsList {
		if channelsList[i].ID == chID {
			targetChannel = &channelsList[i]
			break
		}
	}
	if targetChannel == nil {
		writeNotificationJSONError(w, http.StatusNotFound, "notification channel not found")
		return
	}

	chType := strings.ToUpper(strings.TrimSpace(targetChannel.Type))
	dCtx := contracts.DeliveryContext{
		DeliveryID:     uuid.NewString(),
		OrganizationID: wsID.String(),
		Event:          catalog.EventReviewCompleted,
		Criticality:    enums.CriticalityTransactional,
		Title:          "ScanDrix Test Alert",
		Body:           fmt.Sprintf("Your %s notification channel is connected and verified.", chType),
		CtaURL:         "https://app.scandrix.dev/organization/notifications",
		Category:       "notification_test",
		Metadata: map[string]any{
			"repoName":        "scandrix/connectivity-check",
			"highestSeverity": string(targetChannel.Severity),
		},
		CorrelationID: "test-" + chID.String(),
	}

	var deliverErr error
	switch chType {
	case "SLACK":
		dCtx.Metadata["slackWebhookUrl"] = targetChannel.Target
		deliverErr = channels.NewSlackChannelAdapter("").Deliver(r.Context(), dCtx)
	case "DISCORD":
		dCtx.Metadata["discordWebhookUrl"] = targetChannel.Target
		deliverErr = channels.NewDiscordChannelAdapter("").Deliver(r.Context(), dCtx)
	case "TEAMS":
		dCtx.Metadata["teamsWebhookUrl"] = targetChannel.Target
		deliverErr = channels.NewTeamsChannelAdapter("").Deliver(r.Context(), dCtx)
	case "WEBHOOK":
		dCtx.Metadata["webhookUrl"] = targetChannel.Target
		deliverErr = channels.NewWebhookChannelAdapter("", "").Deliver(r.Context(), dCtx)
	case "EMAIL":
		if c.mailer == nil {
			writeNotificationJSONError(w, http.StatusServiceUnavailable, "email delivery is not configured on this server (missing RESEND_API_KEY, BREVO_SMTP_*, or SMTP_HOST)")
			return
		}
		htmlBody := `<p><strong>ScanDrix Test Alert</strong></p><p>Your workspace notification channel is connected and verified.</p>`
		plainBody := "ScanDrix Test Alert\n\nYour workspace notification channel is connected and verified."
		deliverErr = c.mailer.SendRawHTML(r.Context(), targetChannel.Target, "ScanDrix Test Notification", htmlBody, plainBody, "notification_test")
	default:
		writeNotificationJSONError(w, http.StatusBadRequest, "unsupported notification channel type")
		return
	}

	if deliverErr != nil {
		writeNotificationJSONError(w, http.StatusBadGateway, "test delivery failed: "+deliverErr.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":   true,
		"channelId": targetChannel.ID.String(),
		"type":      chType,
	})
}

func normalizeAndValidateNotificationChannel(chType, target, severity string, requireTarget bool) (string, string, models.FindingSeverity, error) {
	upperType := strings.ToUpper(strings.TrimSpace(chType))
	switch upperType {
	case "SLACK", "DISCORD", "TEAMS", "WEBHOOK", "EMAIL":
	default:
		return "", "", "", errors.New("unsupported notification channel type: allowed values are SLACK, DISCORD, TEAMS, WEBHOOK, EMAIL")
	}

	cleanTarget := strings.TrimSpace(target)
	if requireTarget && cleanTarget == "" {
		return "", "", "", errors.New("target url/email is required")
	}
	if cleanTarget != "" {
		if upperType == "EMAIL" {
			if strings.ContainsAny(cleanTarget, "\r\n<>") {
				return "", "", "", errors.New("invalid notification email address")
			}
			parsed, err := mail.ParseAddress(cleanTarget)
			if err != nil || parsed == nil || !strings.Contains(parsed.Address, "@") || !strings.EqualFold(parsed.Address, cleanTarget) {
				return "", "", "", errors.New("invalid notification email address")
			}
			cleanTarget = parsed.Address
		} else {
			if _, err := netguard.Validate(cleanTarget, netguard.Options{BlockPrivateNetworks: true}); err != nil {
				return "", "", "", errors.New("invalid notification webhook URL: destination blocked by security policy")
			}
		}
	}

	upperSev := strings.ToUpper(strings.TrimSpace(severity))
	if upperSev == "" {
		upperSev = string(models.SeverityHigh)
	}
	switch models.FindingSeverity(upperSev) {
	case models.SeverityInfo, models.SeverityLow, models.SeverityMedium, models.SeverityHigh, models.SeverityCritical:
	default:
		return "", "", "", errors.New("invalid severity filter: allowed values are INFO, LOW, MEDIUM, HIGH, CRITICAL")
	}

	return upperType, cleanTarget, models.FindingSeverity(upperSev), nil
}

func writeNotificationJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSONError(w, nil, status, msg, nil)
}
