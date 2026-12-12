package controllers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/warehouse"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/templates"
)

// WarehouseController exposes HTTP REST endpoints for enterprise BI warehouse synchronization.
type WarehouseController struct {
	syncer     *warehouse.WarehouseSyncer
	ownerRepo  any
	mailer     mailer.EmailSender
	appBaseURL string
}

// NewWarehouseController initializes the warehouse HTTP controller.
func NewWarehouseController(repo *database.Repository) *WarehouseController {
	return &WarehouseController{
		syncer:    warehouse.NewWarehouseSyncer(repo),
		ownerRepo: repo,
	}
}

// SetMailer attaches transactional email delivery for completed warehouse export syncs.
func (c *WarehouseController) SetMailer(sender mailer.EmailSender, ownerLookup any, appBaseURL string) {
	if c != nil {
		c.mailer = sender
		if ownerLookup != nil {
			c.ownerRepo = ownerLookup
		}
		c.appBaseURL = normalizeMailBaseURL(appBaseURL)
	}
}

// NewWarehouseControllerWithStore initializes the warehouse controller with an explicit store.
func NewWarehouseControllerWithStore(store warehouse.WarehouseStore) *WarehouseController {
	return &WarehouseController{
		syncer: warehouse.NewWarehouseSyncerWithStore(store),
	}
}

// RegisterDriver registers or overrides a warehouse driver on the controller's syncer (useful for custom transports/tests).
func (c *WarehouseController) RegisterDriver(driver warehouse.WarehouseDriver) {
	if c != nil && c.syncer != nil && driver != nil {
		c.syncer.RegisterDriver(driver)
	}
}

// Routes mounts the controller endpoints.
func (c *WarehouseController) Routes() chi.Router {
	r := chi.NewRouter()
	c.RegisterRoutes(r)
	return r
}

// RegisterRoutes registers the individual warehouse endpoints onto a router.
func (c *WarehouseController) RegisterRoutes(r chi.Router) {
	r.Get("/config", c.HandleGetConfig)
	r.Get("/{workspaceId}/config", c.HandleGetConfig)

	r.Put("/config", c.HandleSaveConfig)
	r.Put("/{workspaceId}/config", c.HandleSaveConfig)

	r.Post("/test", c.HandleTestConnection)
	r.Post("/{workspaceId}/test", c.HandleTestConnection)

	r.Post("/sync", c.HandleTriggerSync)
	r.Post("/{workspaceId}/sync", c.HandleTriggerSync)

	r.Get("/history", c.HandleGetHistory)
	r.Get("/{workspaceId}/history", c.HandleGetHistory)

	r.Get("/schema-ddl", c.HandleGetSchemaDDL)
	r.Get("/{workspaceId}/schema-ddl", c.HandleGetSchemaDDL)

	r.Get("/preview-payload", c.HandlePreviewPayload)
	r.Get("/{workspaceId}/preview-payload", c.HandlePreviewPayload)
}

func (c *WarehouseController) resolveWorkspaceID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	ctxWsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || ctxWsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Unauthorized", nil)
		return uuid.Nil, false
	}

	if wsIDStr := chi.URLParam(r, "workspaceId"); wsIDStr != "" {
		parsed, err := uuid.Parse(wsIDStr)
		if err != nil || parsed == uuid.Nil {
			writeJSONError(w, r, http.StatusBadRequest, "Invalid workspace ID", err)
			return uuid.Nil, false
		}
		if parsed != ctxWsID {
			writeJSONError(w, r, http.StatusForbidden, "Forbidden", nil)
			return uuid.Nil, false
		}
	}

	if qID := r.URL.Query().Get("workspace_id"); qID != "" {
		parsed, err := uuid.Parse(qID)
		if err != nil || parsed == uuid.Nil {
			writeJSONError(w, r, http.StatusBadRequest, "Invalid workspace ID", err)
			return uuid.Nil, false
		}
		if parsed != ctxWsID {
			writeJSONError(w, r, http.StatusForbidden, "Forbidden", nil)
			return uuid.Nil, false
		}
	}

	return ctxWsID, true
}

func writeWarehouseStoreError(w http.ResponseWriter, r *http.Request, wsID uuid.UUID, op string, err error) {
	if errors.Is(err, warehouse.ErrStoreUnavailable) {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Warehouse persistence service is unavailable", nil)
		return
	}
	if errors.Is(err, warehouse.ErrNotConfigured) {
		writeJSONError(w, r, http.StatusBadRequest, "Warehouse destination is not configured for this workspace", nil)
		return
	}
	slog.Error("warehouse operation failed", "op", op, "workspace_id", wsID, "error", err)
	writeJSONError(w, r, http.StatusInternalServerError, "Failed to process warehouse request", err)
}

// HandleGetConfig retrieves the configured warehouse settings for the workspace.
func (c *WarehouseController) HandleGetConfig(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.resolveWorkspaceID(w, r)
	if !ok {
		return
	}

	cfg, err := c.syncer.GetConfig(r.Context(), wsID)
	if err != nil {
		writeWarehouseStoreError(w, r, wsID, "get_config", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cfg)
}

// HandleSaveConfig saves or updates the warehouse credentials and parameters.
func (c *WarehouseController) HandleSaveConfig(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.resolveWorkspaceID(w, r)
	if !ok {
		return
	}

	var payload warehouse.WarehouseConfig
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Malformed JSON request body", err)
		return
	}

	payload.WorkspaceID = wsID
	saved, err := c.syncer.SaveConfig(r.Context(), &payload)
	if err != nil {
		writeWarehouseStoreError(w, r, wsID, "save_config", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(saved)
}

// HandleTestConnection tests connection to Snowflake or Google BigQuery.
func (c *WarehouseController) HandleTestConnection(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.resolveWorkspaceID(w, r)
	if !ok {
		return
	}

	var payload warehouse.WarehouseConfig
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "Malformed JSON request body", err)
			return
		}
	}

	// Never trust caller-supplied workspace_id inside request body.
	payload.WorkspaceID = wsID

	if payload.Type == "" {
		existing, err := c.syncer.GetConfig(r.Context(), wsID)
		if err != nil {
			writeWarehouseStoreError(w, r, wsID, "test_connection_load", err)
			return
		}
		if existing != nil {
			payload = *existing
			payload.WorkspaceID = wsID
		} else {
			payload.Type = warehouse.WarehouseTypeSnowflake
		}
	}

	result, err := c.syncer.TestConnection(r.Context(), &payload)
	if err != nil && result == nil {
		if errors.Is(err, warehouse.ErrStoreUnavailable) {
			writeWarehouseStoreError(w, r, wsID, "test_connection", err)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, "Failed to validate warehouse connection", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if result != nil && !result.Success {
		w.WriteHeader(http.StatusUnprocessableEntity)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_ = json.NewEncoder(w).Encode(result)
}

// HandleTriggerSync triggers on-demand ELT batch ingestion.
func (c *WarehouseController) HandleTriggerSync(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.resolveWorkspaceID(w, r)
	if !ok {
		return
	}

	dryRun := r.URL.Query().Get("dry_run") == "true"
	run, err := c.syncer.TriggerSync(r.Context(), wsID, dryRun)
	if err != nil && run == nil {
		writeWarehouseStoreError(w, r, wsID, "trigger_sync", err)
		return
	}

	if !dryRun && c.mailer != nil && run != nil && run.Status == "SUCCESS" {
		ownerEmail, ownerName, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.ownerRepo, wsID)
		if ownerEmail == "" {
			ownerEmail = actorEmailFromContext(r.Context())
		}
		if ownerEmail != "" {
			_ = c.mailer.SendDataExportReadyEmail(r.Context(), ownerEmail, templates.DataExportReadyDetails{
				RecipientName: ownerName,
				OrgName:       orgName,
				ExportType:    string(run.WarehouseType) + " Warehouse Sync",
				RecordCount:   run.TotalRecords,
				DownloadURL:   normalizeMailBaseURL(c.appBaseURL) + "/organization/audit-logs",
				ExpiresAt:     time.Now().UTC().Add(24 * time.Hour),
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(run)
}

// HandleGetHistory returns the past ELT synchronization audit log.
func (c *WarehouseController) HandleGetHistory(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.resolveWorkspaceID(w, r)
	if !ok {
		return
	}

	limit := 25
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 100 {
		limit = 100
	}

	runs, err := c.syncer.GetHistory(r.Context(), wsID, limit)
	if err != nil {
		writeWarehouseStoreError(w, r, wsID, "get_history", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(runs)
}

// HandleGetSchemaDDL returns destination DDL script.
func (c *WarehouseController) HandleGetSchemaDDL(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.resolveWorkspaceID(w, r)
	if !ok {
		return
	}

	whTypeStr := strings.ToLower(r.URL.Query().Get("type"))
	whType := warehouse.WarehouseTypeSnowflake
	if whTypeStr == "bigquery" {
		whType = warehouse.WarehouseTypeBigQuery
	}

	ddl, err := c.syncer.GetSchemaDDL(r.Context(), wsID, whType)
	if err != nil {
		writeWarehouseStoreError(w, r, wsID, "schema_ddl", err)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(ddl))
}

// HandlePreviewPayload returns the formatted batch payload.
func (c *WarehouseController) HandlePreviewPayload(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.resolveWorkspaceID(w, r)
	if !ok {
		return
	}

	whTypeStr := strings.ToLower(r.URL.Query().Get("type"))
	whType := warehouse.WarehouseTypeSnowflake
	if whTypeStr == "bigquery" {
		whType = warehouse.WarehouseTypeBigQuery
	}

	payload, err := c.syncer.FormatBatchPayload(r.Context(), wsID, whType)
	if err != nil {
		writeWarehouseStoreError(w, r, wsID, "preview_payload", err)
		return
	}

	if whType == warehouse.WarehouseTypeSnowflake {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(payload))
}
