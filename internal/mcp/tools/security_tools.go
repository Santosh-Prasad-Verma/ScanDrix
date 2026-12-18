package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
)

// SecurityFindingSummary mirrors tracked Deep Scan findings for MCP consumption.
type SecurityFindingSummary struct {
	ID                 string `json:"id"`
	RepositoryID       string `json:"repositoryId"`
	SecurityScanID     string `json:"securityScanId,omitempty"`
	Title              string `json:"title"`
	Description        string `json:"description"`
	FilePath           string `json:"filePath"`
	StartLine          int    `json:"startLine"`
	EndLine            int    `json:"endLine"`
	Severity           string `json:"severity"`
	Status             string `json:"status"`
	Remediation        string `json:"remediation,omitempty"`
	VulnerabilityClass string `json:"vulnerabilityClass,omitempty"`
	CWE                string `json:"cwe,omitempty"`
	VEXStatus          string `json:"vexStatus,omitempty"`
	Fingerprint        string `json:"fingerprint"`
}

// SecurityScanSummary mirrors Deep Scan job telemetry for MCP consumption.
type SecurityScanSummary struct {
	UUID         string   `json:"uuid"`
	RepositoryID string   `json:"repositoryId"`
	Repository   string   `json:"repository"`
	Status       string   `json:"status"`
	Mode         string   `json:"mode"`
	MaxUsd       *float64 `json:"maxUsd,omitempty"`
	MaxTokens    *int64   `json:"maxTokens,omitempty"`
	SpendUsd     float64  `json:"spendUsd"`
	CreatedAt    string   `json:"createdAt"`
}

// SecurityBackend defines tenant-scoped operations backing the ScanDrix Secure MCP tools.
type SecurityBackend interface {
	ListSecurityFindings(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, statusFilter string, focusMode bool, limit int) ([]SecurityFindingSummary, error)
	UpdateSecurityFinding(ctx context.Context, wsID, findingID uuid.UUID, status, vexStatus, note string) (*SecurityFindingSummary, error)
	ListSecurityScans(ctx context.Context, wsID uuid.UUID, limit int) ([]SecurityScanSummary, error)
	StartSecurityScan(ctx context.Context, wsID, repoID uuid.UUID, mode string, maxUsd *float64, maxTokens *int64) (*SecurityScanSummary, error)
}

// SetSecurity attaches the SecurityBackend to LiveBackends cleanly.
func (b *LiveBackends) SetSecurity(sec SecurityBackend) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.Security = sec
	b.mu.Unlock()
}

func (b *LiveBackends) getSecurity() SecurityBackend {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.Security
}

// GetSecurityToolsWithBackends binds ScanDrix Secure v2 MCP tools to durable multi-tenant storage.
func GetSecurityToolsWithBackends(backends *LiveBackends) []MCPTool {
	return []MCPTool{
		{
			Name:        "list_security_findings",
			Description: "List Deep Scan security findings for the authenticated workspace, optionally filtered by repositoryId, status, and Focus Mode (critical/high + up to 20 medium class-first).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repositoryId": map[string]string{"type": "string", "description": "Optional repository UUID"},
					"status":       map[string]string{"type": "string", "description": "Optional status filter (OPEN, RESOLVED, DISMISSED, ACCEPTED_RISK, FALSE_POSITIVE)"},
					"focusMode":    map[string]string{"type": "boolean", "description": "Enable Focus Mode class-first ordering with <=20 medium spillover"},
					"limit":        map[string]string{"type": "integer", "description": "Maximum results (default 100)"},
				},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				sec := backends.getSecurity()
				if sec == nil {
					return map[string]any{"status": "unavailable", "reason": "security_backend_not_configured", "findings": []any{}}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				var repoID *uuid.UUID
				if rawRepo, _ := args["repositoryId"].(string); strings.TrimSpace(rawRepo) != "" {
					parsed, pErr := uuid.Parse(strings.TrimSpace(rawRepo))
					if pErr != nil {
						return nil, fmt.Errorf("invalid repositoryId UUID")
					}
					repoID = &parsed
				}
				statusFilter, _ := args["status"].(string)
				focusMode, _ := args["focusMode"].(bool)
				limit := 100
				if v, ok := args["limit"].(float64); ok && v > 0 {
					limit = int(v)
				}
				findings, err := sec.ListSecurityFindings(ctx, wsID, repoID, strings.TrimSpace(statusFilter), focusMode, limit)
				if err != nil {
					return nil, err
				}
				return map[string]any{"focusMode": focusMode, "count": len(findings), "findings": findings}, nil
			},
		},
		{
			Name:        "update_security_finding",
			Description: "Update status, VEX assessment, or triage note for a Deep Scan security finding.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"findingId": map[string]string{"type": "string", "description": "Security finding UUID"},
					"status":    map[string]string{"type": "string", "description": "OPEN, RESOLVED, DISMISSED, ACCEPTED_RISK, or FALSE_POSITIVE"},
					"vexStatus": map[string]string{"type": "string", "description": "Optional VEX state (affected, not_affected, fixed, under_investigation)"},
					"note":      map[string]string{"type": "string", "description": "Optional triage note or justification"},
				},
				"required": []string{"findingId", "status"},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				sec := backends.getSecurity()
				if sec == nil {
					return nil, fmt.Errorf("security backend unavailable")
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				rawID, _ := args["findingId"].(string)
				findingUUID, pErr := uuid.Parse(strings.TrimSpace(rawID))
				if pErr != nil {
					return nil, fmt.Errorf("invalid findingId UUID")
				}
				status, _ := args["status"].(string)
				vexStatus, _ := args["vexStatus"].(string)
				note, _ := args["note"].(string)
				return sec.UpdateSecurityFinding(ctx, wsID, findingUUID, status, vexStatus, note)
			},
		},
		{
			Name:        "list_security_scans",
			Description: "List Deep Scan jobs for the authenticated workspace including spend, mode, and checkpoint availability.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]string{"type": "integer", "description": "Maximum scans to return (default 20)"},
				},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				sec := backends.getSecurity()
				if sec == nil {
					return map[string]any{"status": "unavailable", "reason": "security_backend_not_configured", "scans": []any{}}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				limit := 20
				if v, ok := args["limit"].(float64); ok && v > 0 {
					limit = int(v)
				}
				scans, err := sec.ListSecurityScans(ctx, wsID, limit)
				if err != nil {
					return nil, err
				}
				return map[string]any{"count": len(scans), "scans": scans}, nil
			},
		},
		{
			Name:        "start_security_scan",
			Description: "Start a new Deep Scan job for a repository with optional dual spend/token budget thresholds.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repositoryId": map[string]string{"type": "string", "description": "Target tracked repository UUID"},
					"mode":         map[string]string{"type": "string", "description": "Scan mode: incremental or full"},
					"maxUsd":       map[string]string{"type": "number", "description": "Optional USD spend ceiling"},
					"maxTokens":    map[string]string{"type": "integer", "description": "Optional token ceiling"},
				},
				"required": []string{"repositoryId"},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				sec := backends.getSecurity()
				if sec == nil {
					return nil, fmt.Errorf("security backend unavailable")
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				rawRepo, _ := args["repositoryId"].(string)
				repoUUID, pErr := uuid.Parse(strings.TrimSpace(rawRepo))
				if pErr != nil {
					return nil, fmt.Errorf("invalid repositoryId UUID")
				}
				mode, _ := args["mode"].(string)
				var maxUsd *float64
				if v, ok := args["maxUsd"].(float64); ok && v > 0 {
					maxUsd = &v
				}
				var maxTokens *int64
				if v, ok := args["maxTokens"].(float64); ok && v > 0 {
					t := int64(v)
					maxTokens = &t
				}
				return sec.StartSecurityScan(ctx, wsID, repoUUID, mode, maxUsd, maxTokens)
			},
		},
	}
}
