package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/workflows"
	"github.com/scandrix/backend/pkg/models"
)

type cloudflareWorkflowOutboxRepo interface {
	InsertOutboxEvent(ctx context.Context, evt *models.OutboxRecord) error
}

// buildCloudflareWorkflowCallbackHandler handles signed callbacks from workers/cloudflare-ops
// for durable symbol re-indexing, trial nurturing milestones, and watchdog sweeps.
func buildCloudflareWorkflowCallbackHandler(
	cfg *config.Config,
	repo cloudflareWorkflowOutboxRepo,
	router *failover.Router,
	logger *slog.Logger,
) http.HandlerFunc {
	if logger == nil {
		logger = slog.Default()
	}
	var secret string
	if cfg != nil {
		secret = strings.TrimSpace(cfg.CloudflareWorkflowCallbackSecret)
	}

	return func(w http.ResponseWriter, r *http.Request) {
		if secret == "" {
			http.Error(w, `{"error":"cloudflare workflow callback secret not configured"}`, http.StatusServiceUnavailable)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, `{"error":"failed reading request body"}`, http.StatusBadRequest)
			return
		}

		tsHeader := r.Header.Get("X-ScanDrix-Workflow-Timestamp")
		sigHeader := r.Header.Get("X-ScanDrix-Workflow-Signature")
		if err := workflows.VerifyCallback(secret, tsHeader, sigHeader, rawBody, time.Now().UTC()); err != nil {
			logger.Warn("Rejected Cloudflare Workflow callback with invalid signature", "error", err)
			http.Error(w, `{"error":"invalid workflow callback signature"}`, http.StatusUnauthorized)
			return
		}

		var payload struct {
			Event       string `json:"event"`
			WorkspaceID string `json:"workspace_id"`
		}
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			http.Error(w, `{"error":"invalid json payload"}`, http.StatusBadRequest)
			return
		}
		evtType := strings.TrimSpace(payload.Event)
		switch evtType {
		case "workflow.repo_reindex", "workflow.trial_nurturing", "workflow.watchdog_sweep", "billing.trial_expiring":
		default:
			http.Error(w, `{"error":"unsupported workflow callback event"}`, http.StatusBadRequest)
			return
		}

		wsID, _ := uuid.Parse(strings.TrimSpace(payload.WorkspaceID))
		if router != nil && router.HasAnyRemoteTier() {
			if _, pubErr := router.PublishWithPriority(r.Context(), evtType, rawBody, 5, payload.WorkspaceID); pubErr == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"queued"}`))
				return
			}
		}

		if repo != nil {
			err := repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
				ID:          uuid.New(),
				WorkspaceID: wsID,
				EventType:   evtType,
				Payload:     rawBody,
				Status:      models.OutboxPending,
			})
			if err != nil {
				logger.Error("Failed persisting Cloudflare Workflow callback into outbox", "event", evtType, "error", err)
				http.Error(w, `{"error":"failed persisting callback"}`, http.StatusInternalServerError)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}
}

var _ cloudflareWorkflowOutboxRepo = (*database.Repository)(nil)
