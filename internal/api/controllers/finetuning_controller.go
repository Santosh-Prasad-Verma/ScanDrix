package controllers

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/finetuning"
	"github.com/scandrix/backend/internal/notifications/templates"
)

const (
	defaultFineTuningExportLimit = 1000
	maxFineTuningExportLimit     = 5000
)

// FineTuningController exposes HTTP endpoints to export training corpora from human review feedback.
type FineTuningController struct {
	repo       finetuning.FinetuningRepository
	ownerRepo  any
	mailer     mailer.EmailSender
	appBaseURL string
}

// NewFineTuningController instantiates the fine-tuning export controller.
func NewFineTuningController(repo *database.Repository) *FineTuningController {
	var store finetuning.FinetuningRepository
	if repo != nil {
		store = repo
	}
	return &FineTuningController{repo: store, ownerRepo: repo}
}

// SetMailer attaches transactional email delivery for dataset export readiness notifications.
func (c *FineTuningController) SetMailer(sender mailer.EmailSender, ownerLookup any, appBaseURL string) {
	if c != nil {
		c.mailer = sender
		if ownerLookup != nil {
			c.ownerRepo = ownerLookup
		}
		c.appBaseURL = normalizeMailBaseURL(appBaseURL)
	}
}

// NewFineTuningControllerWithStore instantiates the fine-tuning export controller with an explicit store.
func NewFineTuningControllerWithStore(store finetuning.FinetuningRepository) *FineTuningController {
	return &FineTuningController{repo: store}
}

// RegisterRoutes registers the export endpoints.
func (c *FineTuningController) RegisterRoutes(r chi.Router) {
	r.Get("/export", c.HandleExportDataset)
	r.Get("/{workspaceId}/export", c.HandleExportDataset)
}

// HandleExportDataset streams the dataset in JSONL format for fine-tuning LoRA or foundation models.
func (c *FineTuningController) HandleExportDataset(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if wsIDStr := chi.URLParam(r, "workspaceId"); wsIDStr != "" {
		parsed, err := uuid.Parse(wsIDStr)
		if err != nil {
			http.Error(w, "Invalid workspace ID", http.StatusBadRequest)
			return
		}
		if parsed != wsID {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}

	if c.repo == nil {
		http.Error(w, "Fine-tuning export service is unavailable", http.StatusServiceUnavailable)
		return
	}

	formatParam := strings.ToLower(r.URL.Query().Get("format"))
	format := finetuning.FormatChat
	switch formatParam {
	case "dpo":
		format = finetuning.FormatDPO
	case "completion":
		format = finetuning.FormatCompletion
	case "openai", "chat":
		format = finetuning.FormatChat
	}

	includeDismissed := false
	if inc := r.URL.Query().Get("include_dismissed"); inc != "" {
		includeDismissed, _ = strconv.ParseBool(inc)
	}

	limit := defaultFineTuningExportLimit
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsedLimit, err := strconv.Atoi(l); err == nil && parsedLimit > 0 {
			limit = parsedLimit
		}
	}
	if limit > maxFineTuningExportLimit {
		limit = maxFineTuningExportLimit
	}

	opts := finetuning.ExportOptions{
		WorkspaceID:      wsID,
		Format:           format,
		IncludeDismissed: includeDismissed,
		Limit:            limit,
	}

	var buf bytes.Buffer
	count, err := finetuning.ExportDataset(r.Context(), c.repo, opts, &buf)
	if err != nil {
		slog.Error("failed exporting fine-tuning dataset",
			"workspace_id", wsID,
			"format", format,
			"error", err,
		)
		http.Error(w, "Failed to export fine-tuning dataset", http.StatusInternalServerError)
		return
	}
	if c.mailer != nil && count > 0 {
		recipient := actorEmailFromContext(r.Context())
		recipientName, orgName := "", "your workspace"
		if recipient == "" {
			recipient, recipientName, orgName = resolveWorkspaceOwnerAndName(r.Context(), c.ownerRepo, wsID)
		} else {
			_, _, orgName = resolveWorkspaceOwnerAndName(r.Context(), c.ownerRepo, wsID)
		}
		if recipient != "" {
			_ = c.mailer.SendDataExportReadyEmail(r.Context(), recipient, templates.DataExportReadyDetails{
				RecipientName: recipientName,
				OrgName:       orgName,
				ExportType:    fmt.Sprintf("Fine-Tuning Dataset (%s)", format),
				RecordCount:   count,
				DownloadURL:   normalizeMailBaseURL(c.appBaseURL) + "/organization/audit-logs",
				ExpiresAt:     time.Now().UTC().Add(24 * time.Hour),
			})
		}
	}

	filename := fmt.Sprintf("scandrix-finetuning-%s-%s.jsonl", wsID.String()[:8], format)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
