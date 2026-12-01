package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/netguard"
	notifapp "github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/pkg/models"
)

// NotificationRepository defines the data access contract for notification channels (Clean Architecture).
type NotificationRepository interface {
	ListNotificationChannels(ctx context.Context, wsID uuid.UUID) ([]models.NotificationChannel, error)
	CreateNotificationChannel(ctx context.Context, wsID uuid.UUID, chType, target string, severity models.FindingSeverity) (*models.NotificationChannel, error)
}

// NotificationController manages channel alert destinations, in-app inbox, and notification routing policies.
type NotificationController struct {
	repo       NotificationRepository
	db         *database.Repository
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

	return r
}

func (c *NotificationController) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"failed listing notifications"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, canFlush := w.(http.Flusher)

	ch := make(chan []byte, 16)
	c.sseSvc.AddConnection(userKey, ch)
	defer c.sseSvc.RemoveConnection(userKey, ch)

	_, _ = fmt.Fprintf(w, "event: connected\ndata: {\"ok\":true}\n\n")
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
			_, _ = w.Write(msg)
			if canFlush {
				flusher.Flush()
			}
		case <-ticker.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			if canFlush {
				flusher.Flush()
			}
		}
	}
}

func (c *NotificationController) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	notifID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, `{"error":"invalid notification id"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.db == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]any{})
		return
	}
	rules, qErr := c.db.ListNotificationRoutingRules(r.Context(), wsID)
	if qErr != nil {
		http.Error(w, `{"error":"failed listing routing rules"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rules)
}

func (c *NotificationController) handleUpsertRoutingRule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	var req notifapp.UpsertRuleDto
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}
	if c.db != nil {
		if err := c.db.UpsertNotificationRoutingRule(r.Context(), wsID, req.Event, req.Role, req.Channels, req.Delete); err != nil {
			http.Error(w, `{"error":"failed saving routing rule"}`, http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (c *NotificationController) handleResetRoutingRules(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var channels []models.NotificationChannel
	if c.repo != nil {
		var err error
		channels, err = c.repo.ListNotificationChannels(r.Context(), wsID)
		if err != nil {
			http.Error(w, `{"error":"failed listing notification channels"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req dtos.NotificationChannelDTO
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Target == "" {
		http.Error(w, `{"error":"target url/email is required"}`, http.StatusBadRequest)
		return
	}

	if req.Severity == "" {
		req.Severity = models.SeverityHigh
	}
	if req.Type == "" {
		req.Type = "WEBHOOK"
	}
	upperType := strings.ToUpper(strings.TrimSpace(req.Type))
	if upperType == "WEBHOOK" || upperType == "SLACK" || upperType == "DISCORD" {
		if _, err := netguard.Validate(req.Target, netguard.Options{BlockPrivateNetworks: true}); err != nil {
			http.Error(w, `{"error":"invalid notification webhook URL: destination blocked by security policy"}`, http.StatusBadRequest)
			return
		}
	}

	ch, err := c.repo.CreateNotificationChannel(r.Context(), wsID, req.Type, req.Target, req.Severity)
	if err != nil {
		http.Error(w, `{"error":"failed creating notification channel"}`, http.StatusInternalServerError)
		return
	}

	req.ID = ch.ID
	req.Enabled = ch.Enabled

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(req)
}
