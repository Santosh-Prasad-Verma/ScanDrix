package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/audit"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/pkg/models"
)

// AuditRepository defines the data access contract for compliance audit logging and pentest reporting (Clean Architecture).
type AuditRepository interface {
	ListAuditLogs(ctx context.Context, wsID uuid.UUID, limit int) ([]models.AuditLogRecord, error)
	CreatePentestAuditReport(ctx context.Context, report *models.PentestAuditReportRecord) error
	GetPentestAuditReport(ctx context.Context, wsID, reportID uuid.UUID) (*models.PentestAuditReportRecord, error)
	ListPentestAuditReports(ctx context.Context, wsID uuid.UUID, limit, offset int) ([]models.PentestAuditReportRecord, error)
}

// AuditController handles compliance audit log queries and SIEM streaming exports.
type AuditController struct {
	repo     AuditRepository
	streamer *audit.SIEMAuditStreamer
}

// NewAuditController initializes the audit log controller.
func NewAuditController(repo AuditRepository) *AuditController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &AuditController{
		repo:     repo,
		streamer: audit.NewSIEMAuditStreamer(),
	}
}

// Routes mounts the audit log endpoints.
func (c *AuditController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", c.handleListAuditLogs)
	r.Get("/export", c.handleExportSIEM)
	r.Get("/evidence-pack", c.handleExportEvidencePack)
	r.Get("/pentest-reports", c.handleListPentestReports)
	r.Post("/pentest-reports", c.handleCreatePentestReport)
	r.Get("/pentest-reports/{reportId}", c.handleGetPentestReport)

	return r
}

// requireAuditAdminOrOwner enforces E9 fail-closed role authorization.
func requireAuditAdminOrOwner(r *http.Request) bool {
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil {
		return false
	}
	return rbac.NewPolicyEngine().Can(profile.Role, rbac.ActionUpdate, rbac.ResourceWorkspace)
}

func (c *AuditController) handleListAuditLogs(w http.ResponseWriter, r *http.Request) {
	wsIDStr := chi.URLParam(r, "workspaceId")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid workspace id"}`, http.StatusBadRequest)
		return
	}

	ctxWsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || ctxWsID != wsID {
		http.Error(w, `{"error":"forbidden: workspace access denied"}`, http.StatusForbidden)
		return
	}

	limit := 100
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if parsed, err := strconv.Atoi(lStr); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}

	if c.repo == nil {
		// An empty list is indistinguishable from "no audit events", so an
		// unavailable source must not be rendered as an empty result.
		http.Error(w, `{"error":"audit logs unavailable: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	logs, err := c.repo.ListAuditLogs(r.Context(), wsID, limit)
	if err != nil {
		slog.Error("Failed querying audit logs", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"failed querying audit logs"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(logs)
}

func (c *AuditController) handleExportSIEM(w http.ResponseWriter, r *http.Request) {
	wsIDStr := chi.URLParam(r, "workspaceId")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid workspace id"}`, http.StatusBadRequest)
		return
	}

	ctxWsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || ctxWsID != wsID {
		http.Error(w, `{"error":"forbidden: workspace access denied"}`, http.StatusForbidden)
		return
	}

	format := r.URL.Query().Get("format") // "cef", "syslog", "json"
	if format == "" {
		format = "cef"
	}

	limit := 500
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if parsed, err := strconv.Atoi(lStr); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}

	if c.repo == nil {
		// A SIEM export that returns 200 with an empty body is read by a SOC
		// as "zero security events in this period". That is the most dangerous
		// possible failure mode for an audit trail, so an unavailable source
		// must be an error (AUDIT_REMEDIATION.md F-10).
		slog.Error("audit.export.no_data_source", "workspace_id", wsID)
		http.Error(w, `{"error":"audit export unavailable: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	logs, err := c.repo.ListAuditLogs(r.Context(), wsID, limit)
	if err != nil {
		slog.Error("Failed querying audit logs for export", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"failed querying audit logs for export"}`, http.StatusInternalServerError)
		return
	}

	if format == "json" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"audit-export-%s.json\"", wsID.String()))
		_ = json.NewEncoder(w).Encode(logs)
		return
	}

	// Stream CEF:0 or RFC-5424 text
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"audit-export-%s.cef\"", wsID.String()))

	for _, l := range logs {
		event := audit.EnterpriseAuditEvent{
			EventID:      l.ID,
			WorkspaceID:  l.WorkspaceID,
			ActorID:      l.ActorID,
			ActorEmail:   l.ActorEmail,
			ClientIP:     l.IPAddress,
			Action:       audit.AuditAction(l.Action),
			ResourceType: l.TargetType,
			ResourceID:   l.TargetID,
			Timestamp:    l.CreatedAt,
		}
		if event.Timestamp.IsZero() {
			event.Timestamp = time.Now().UTC()
		}

		if format == "syslog" {
			_, _ = fmt.Fprintln(w, audit.FormatRFC5424(event))
		} else {
			_, _ = fmt.Fprintln(w, audit.FormatCEF(event))
		}
	}
}

func (c *AuditController) handleListPentestReports(w http.ResponseWriter, r *http.Request) {
	if !requireAuditAdminOrOwner(r) {
		http.Error(w, `{"error":"forbidden: admin or owner role required for pentest reports"}`, http.StatusForbidden)
		return
	}
	wsIDStr := chi.URLParam(r, "workspaceId")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid workspace id"}`, http.StatusBadRequest)
		return
	}

	ctxWsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || ctxWsID != wsID {
		http.Error(w, `{"error":"forbidden: workspace access denied"}`, http.StatusForbidden)
		return
	}

	limit := 20
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if parsed, err := strconv.Atoi(lStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	offset := 0
	if oStr := r.URL.Query().Get("offset"); oStr != "" {
		if parsed, err := strconv.Atoi(oStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	if c.repo == nil {
		http.Error(w, `{"error":"pentest reports unavailable: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	reports, err := c.repo.ListPentestAuditReports(r.Context(), wsID, limit, offset)
	if err != nil {
		slog.Error("Failed querying pentest audit reports", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"failed querying pentest audit reports"}`, http.StatusInternalServerError)
		return
	}

	if reports == nil {
		reports = []models.PentestAuditReportRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reports)
}

func (c *AuditController) handleGetPentestReport(w http.ResponseWriter, r *http.Request) {
	if !requireAuditAdminOrOwner(r) {
		http.Error(w, `{"error":"forbidden: admin or owner role required for pentest reports"}`, http.StatusForbidden)
		return
	}
	wsIDStr := chi.URLParam(r, "workspaceId")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid workspace id"}`, http.StatusBadRequest)
		return
	}

	ctxWsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || ctxWsID != wsID {
		http.Error(w, `{"error":"forbidden: workspace access denied"}`, http.StatusForbidden)
		return
	}

	repIDStr := chi.URLParam(r, "reportId")
	repID, err := uuid.Parse(repIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid report id"}`, http.StatusBadRequest)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"pentest reports unavailable: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	rep, err := c.repo.GetPentestAuditReport(r.Context(), wsID, repID)
	if err != nil {
		slog.Error("Failed retrieving pentest audit report", "workspace_id", wsID, "report_id", repID, "error", err)
		http.Error(w, `{"error":"report not found"}`, http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rep)
}

func (c *AuditController) handleCreatePentestReport(w http.ResponseWriter, r *http.Request) {
	if !requireAuditAdminOrOwner(r) {
		http.Error(w, `{"error":"forbidden: admin or owner role required to record pentest reports"}`, http.StatusForbidden)
		return
	}
	wsIDStr := chi.URLParam(r, "workspaceId")
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid workspace id"}`, http.StatusBadRequest)
		return
	}

	ctxWsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || ctxWsID != wsID {
		http.Error(w, `{"error":"forbidden: workspace access denied"}`, http.StatusForbidden)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"pentest reports unavailable: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	var req models.PentestAuditReportRecord
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	// Multi-tenant integrity: guarantee the report belongs to the authenticated workspace
	req.WorkspaceID = wsID
	if err := c.repo.CreatePentestAuditReport(r.Context(), &req); err != nil {
		slog.Error("Failed creating pentest audit report", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"failed persisting pentest report"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(req)
}

func (c *AuditController) handleExportEvidencePack(w http.ResponseWriter, r *http.Request) {
	if !requireAuditAdminOrOwner(r) {
		http.Error(w, `{"error":"forbidden: admin or owner role required for compliance evidence packs"}`, http.StatusForbidden)
		return
	}
	wsID, err := uuid.Parse(chi.URLParam(r, "workspaceId"))
	if err != nil {
		http.Error(w, `{"error":"invalid workspace id"}`, http.StatusBadRequest)
		return
	}
	ctxWsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || ctxWsID != wsID {
		http.Error(w, `{"error":"forbidden: workspace access denied"}`, http.StatusForbidden)
		return
	}
	if c.repo == nil {
		http.Error(w, `{"error":"evidence pack unavailable: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	logs, err := c.repo.ListAuditLogs(r.Context(), wsID, 500)
	if err != nil {
		http.Error(w, `{"error":"failed querying audit logs for evidence pack"}`, http.StatusInternalServerError)
		return
	}
	reports, err := c.repo.ListPentestAuditReports(r.Context(), wsID, 50, 0)
	if err != nil {
		http.Error(w, `{"error":"failed querying pentest reports for evidence pack"}`, http.StatusInternalServerError)
		return
	}

	var unavailable []map[string]string
	var passRate *float64
	if len(reports) == 0 {
		unavailable = append(unavailable, map[string]string{
			"metric": "pentestPassRate",
			"reason": "insufficient_data",
		})
	} else {
		passed := 0
		for _, rep := range reports {
			if rep.PassAssessment {
				passed++
			}
		}
		rate := float64(passed) / float64(len(reports))
		passRate = &rate
	}

	pack := map[string]any{
		"workspaceId":        wsID,
		"generatedAt":        time.Now().UTC().Format(time.RFC3339),
		"postureStatement":   "prepared for",
		"complianceStatus":   "aligned",
		"auditLogCount":      len(logs),
		"pentestReportCount": len(reports),
		"pentestPassRate":    passRate,
		"unavailable":        unavailable,
		"controls": []map[string]string{
			{"framework": "SOC2_CC6.1", "status": "aligned", "evidence": "RBAC + RLS + audit log trail"},
			{"framework": "ISO27001_A.8", "status": "aligned", "evidence": "KMS envelope encryption + DSSE provenance"},
			{"framework": "HIPAA_164.312", "status": "aligned", "evidence": "Zero-retention sweep + isolated sandbox execution"},
		},
	}

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "pdf") {
		passRateLine := "Pentest Pass Rate: Unavailable (insufficient_data)"
		if passRate != nil {
			passRateLine = fmt.Sprintf("Pentest Pass Rate: %.1f%% (%d reports)", *passRate*100.0, len(reports))
		}
		pdfBytes := audit.BuildEvidencePackPDF([]string{
			"ScanDrix Enterprise Compliance Evidence Pack",
			fmt.Sprintf("Workspace ID: %s", wsID.String()),
			fmt.Sprintf("Generated At: %s", time.Now().UTC().Format(time.RFC3339)),
			"Posture Statement: prepared for SOC 2 CC6.1, ISO 27001 A.8, HIPAA 164.312",
			"Compliance Status: aligned",
			fmt.Sprintf("Audit Log Events Reviewed: %d", len(logs)),
			fmt.Sprintf("Pentest Reports Reviewed: %d", len(reports)),
			passRateLine,
			"Controls: RBAC + PostgreSQL FORCE RLS + KMS Envelope + DSSE Attestations",
		})
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"compliance-evidence-pack-%s.pdf\"", wsID.String()))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pdfBytes)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(pack)
}

