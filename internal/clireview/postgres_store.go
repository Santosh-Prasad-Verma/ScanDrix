package clireview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// ErrPostgresStoreUnavailable indicates a Postgres-backed store was constructed without an active DB executor.
var ErrPostgresStoreUnavailable = errors.New("clireview: postgres database executor unavailable")

// postgresTxExecutor abstracts tenant-scoped and system-worker PostgreSQL transactions.
type postgresTxExecutor interface {
	ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(pgx.Tx) error) error
	ExecAsSystem(ctx context.Context, fn func(pgx.Tx) error) error
}

// NewPostgresDashboardStore constructs a PostgreSQL-backed DashboardStore.
func NewPostgresDashboardStore(client *database.Client) *DashboardStore {
	if client == nil || client.Pool == nil {
		return &DashboardStore{
			postgresMode: true,
			exec:         nil,
			reviews:      make(map[string]CliReviewSummary),
		}
	}
	return &DashboardStore{
		postgresMode: true,
		exec:         client,
		reviews:      make(map[string]CliReviewSummary),
	}
}

// NewPostgresDashboardStoreWithExecutor constructs a Postgres DashboardStore using a custom transaction executor (for testing).
func NewPostgresDashboardStoreWithExecutor(exec postgresTxExecutor) *DashboardStore {
	return &DashboardStore{
		postgresMode: true,
		exec:         exec,
		reviews:      make(map[string]CliReviewSummary),
	}
}

// RecordReviewContext persists a CLI review summary into Postgres inside tenant RLS.
func (ds *DashboardStore) RecordReviewContext(ctx context.Context, summary CliReviewSummary) error {
	if !ds.postgresMode {
		ds.RecordReview(summary)
		return nil
	}
	if ds.exec == nil {
		return ErrPostgresStoreUnavailable
	}
	wsID, err := uuid.Parse(strings.TrimSpace(summary.OrganizationID))
	if err != nil || wsID == uuid.Nil {
		return fmt.Errorf("clireview: valid organization UUID is required, got %q", summary.OrganizationID)
	}
	if strings.TrimSpace(summary.ID) == "" {
		summary.ID = uuid.NewString()
	}
	createdAt := summary.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	status := strings.TrimSpace(summary.Status)
	if status == "" {
		status = "COMPLETED"
	}

	return ds.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO cli_review_runs (
				id, workspace_id, correlation_id, summary, issues_count,
				files_analyzed, duration_ms, status, user_email, branch, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (id) DO UPDATE SET
				correlation_id = EXCLUDED.correlation_id,
				summary = EXCLUDED.summary,
				issues_count = EXCLUDED.issues_count,
				files_analyzed = EXCLUDED.files_analyzed,
				duration_ms = EXCLUDED.duration_ms,
				status = EXCLUDED.status,
				user_email = EXCLUDED.user_email,
				branch = EXCLUDED.branch
		`,
			summary.ID, wsID, summary.CorrelationID, summary.Summary, summary.IssuesCount,
			summary.FilesAnalyzed, summary.Duration, status, summary.UserEmail, summary.Branch, createdAt,
		)
		return execErr
	})
}

func (ds *DashboardStore) recordReviewPG(summary CliReviewSummary) {
	if err := ds.RecordReviewContext(context.Background(), summary); err != nil {
		slog.Error("failed persisting CLI review summary to postgres",
			"organization_id", summary.OrganizationID,
			"review_id", summary.ID,
			"error", err,
		)
	}
}

func (ds *DashboardStore) getCliReviewsPG(ctx context.Context, q CliReviewsQuery) (CliReviewsListResponse, error) {
	if ds.exec == nil {
		return CliReviewsListResponse{Items: []CliReviewSummary{}}, ErrPostgresStoreUnavailable
	}
	wsID, err := uuid.Parse(strings.TrimSpace(q.OrganizationID))
	if err != nil || wsID == uuid.Nil {
		return CliReviewsListResponse{Items: []CliReviewSummary{}}, fmt.Errorf("clireview: valid organization UUID is required")
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	searchPattern := ""
	if s := strings.TrimSpace(q.Search); s != "" {
		searchPattern = "%" + strings.ToLower(s) + "%"
	}

	var total int
	items := make([]CliReviewSummary, 0)
	err = ds.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var countQuery string
		var rowsQuery string
		var args []any
		var rowArgs []any

		if searchPattern != "" {
			countQuery = `
				SELECT COUNT(*)
				FROM cli_review_runs
				WHERE workspace_id = $1
				  AND (LOWER(summary) LIKE $2 OR LOWER(branch) LIKE $2 OR LOWER(user_email) LIKE $2)
			`
			args = []any{wsID, searchPattern}
			rowsQuery = `
				SELECT id, workspace_id::text, correlation_id, summary, issues_count,
				       files_analyzed, duration_ms, status, user_email, branch, created_at
				FROM cli_review_runs
				WHERE workspace_id = $1
				  AND (LOWER(summary) LIKE $2 OR LOWER(branch) LIKE $2 OR LOWER(user_email) LIKE $2)
				ORDER BY created_at DESC, id ASC
				LIMIT $3 OFFSET $4
			`
			rowArgs = []any{wsID, searchPattern, limit, offset}
		} else {
			countQuery = `SELECT COUNT(*) FROM cli_review_runs WHERE workspace_id = $1`
			args = []any{wsID}
			rowsQuery = `
				SELECT id, workspace_id::text, correlation_id, summary, issues_count,
				       files_analyzed, duration_ms, status, user_email, branch, created_at
				FROM cli_review_runs
				WHERE workspace_id = $1
				ORDER BY created_at DESC, id ASC
				LIMIT $2 OFFSET $3
			`
			rowArgs = []any{wsID, limit, offset}
		}

		if err := tx.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, rowsQuery, rowArgs...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var item CliReviewSummary
			if scanErr := rows.Scan(
				&item.ID, &item.OrganizationID, &item.CorrelationID, &item.Summary,
				&item.IssuesCount, &item.FilesAnalyzed, &item.Duration, &item.Status,
				&item.UserEmail, &item.Branch, &item.CreatedAt,
			); scanErr != nil {
				return scanErr
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return CliReviewsListResponse{Items: []CliReviewSummary{}}, err
	}
	return CliReviewsListResponse{Items: items, Total: total}, nil
}

func (ds *DashboardStore) getCliReviewByIDPG(ctx context.Context, id, organizationID string) (*CliReviewSummary, error) {
	if ds.exec == nil {
		return nil, ErrPostgresStoreUnavailable
	}
	wsID, err := uuid.Parse(strings.TrimSpace(organizationID))
	if err != nil || wsID == uuid.Nil {
		return nil, errors.New("cli review not found")
	}

	var out CliReviewSummary
	err = ds.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, workspace_id::text, correlation_id, summary, issues_count,
			       files_analyzed, duration_ms, status, user_email, branch, created_at
			FROM cli_review_runs
			WHERE workspace_id = $1 AND id = $2
			LIMIT 1
		`, wsID, id).Scan(
			&out.ID, &out.OrganizationID, &out.CorrelationID, &out.Summary,
			&out.IssuesCount, &out.FilesAnalyzed, &out.Duration, &out.Status,
			&out.UserEmail, &out.Branch, &out.CreatedAt,
		)
	})
	if err != nil {
		return nil, errors.New("cli review not found")
	}
	return &out, nil
}

// NewPostgresSessionStore constructs a PostgreSQL-backed SessionStore.
func NewPostgresSessionStore(client *database.Client) *SessionStore {
	if client == nil || client.Pool == nil {
		return &SessionStore{
			postgresMode: true,
			exec:         nil,
			captures:     make(map[string]*CliSessionCapture),
			events:       make(map[string][]SessionEvent),
		}
	}
	return &SessionStore{
		postgresMode: true,
		exec:         client,
		captures:     make(map[string]*CliSessionCapture),
		events:       make(map[string][]SessionEvent),
	}
}

// NewPostgresSessionStoreWithExecutor constructs a Postgres SessionStore with a custom transaction executor (for testing).
func NewPostgresSessionStoreWithExecutor(exec postgresTxExecutor) *SessionStore {
	return &SessionStore{
		postgresMode: true,
		exec:         exec,
		captures:     make(map[string]*CliSessionCapture),
		events:       make(map[string][]SessionEvent),
	}
}

// SaveCaptureContext persists a session capture into Postgres inside tenant RLS.
func (ss *SessionStore) SaveCaptureContext(ctx context.Context, capture *CliSessionCapture) error {
	if capture == nil {
		return errors.New("capture is required")
	}
	if !ss.postgresMode {
		ss.SaveCapture(capture)
		return nil
	}
	if ss.exec == nil {
		return ErrPostgresStoreUnavailable
	}
	wsID, err := uuid.Parse(strings.TrimSpace(capture.OrganizationID))
	if err != nil || wsID == uuid.Nil {
		return fmt.Errorf("clireview: valid organization UUID is required, got %q", capture.OrganizationID)
	}
	if capture.CaptureID == "" {
		capture.CaptureID = uuid.NewString()
	}
	now := time.Now().UTC()
	createdAt := capture.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	updatedAt := capture.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = now
	}
	signalsBytes, err := json.Marshal(capture.Signals)
	if err != nil {
		signalsBytes = []byte("{}")
	}
	decisionsBytes, err := json.Marshal(capture.ClassifiedDecisions)
	if err != nil {
		decisionsBytes = []byte("[]")
	}
	status := capture.Status
	if status == "" {
		status = "pending"
	}

	return ss.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO cli_session_captures (
				capture_id, workspace_id, team_id, event, summary,
				signals_json, status, classified_decisions_json, classification_source,
				error_message, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (capture_id) DO UPDATE SET
				team_id = EXCLUDED.team_id,
				event = EXCLUDED.event,
				summary = EXCLUDED.summary,
				signals_json = EXCLUDED.signals_json,
				status = EXCLUDED.status,
				classified_decisions_json = EXCLUDED.classified_decisions_json,
				classification_source = EXCLUDED.classification_source,
				error_message = EXCLUDED.error_message,
				updated_at = EXCLUDED.updated_at
		`,
			capture.CaptureID, wsID, capture.TeamID, capture.Event, capture.Summary,
			signalsBytes, status, decisionsBytes, capture.ClassificationSource,
			capture.ErrorMessage, createdAt, updatedAt,
		)
		return execErr
	})
}

func (ss *SessionStore) getCapturePG(ctx context.Context, captureID string) (*CliSessionCapture, bool) {
	if ss.exec == nil || strings.TrimSpace(captureID) == "" {
		return nil, false
	}
	var out CliSessionCapture
	var signalsRaw, decisionsRaw []byte
	err := ss.exec.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT capture_id, workspace_id::text, team_id, event, summary,
			       signals_json, status, classified_decisions_json, classification_source,
			       error_message, created_at, updated_at
			FROM cli_session_captures
			WHERE capture_id = $1
			LIMIT 1
		`, captureID).Scan(
			&out.CaptureID, &out.OrganizationID, &out.TeamID, &out.Event, &out.Summary,
			&signalsRaw, &out.Status, &decisionsRaw, &out.ClassificationSource,
			&out.ErrorMessage, &out.CreatedAt, &out.UpdatedAt,
		)
	})
	if err != nil {
		return nil, false
	}
	if len(signalsRaw) > 0 && string(signalsRaw) != "null" {
		var sig CliSessionSignals
		if json.Unmarshal(signalsRaw, &sig) == nil {
			out.Signals = &sig
		}
	}
	if len(decisionsRaw) > 0 && string(decisionsRaw) != "null" {
		_ = json.Unmarshal(decisionsRaw, &out.ClassifiedDecisions)
	}
	return &out, true
}

// AppendEventContext persists a coding session event inside tenant RLS.
func (ss *SessionStore) AppendEventContext(ctx context.Context, event SessionEvent) error {
	if !ss.postgresMode {
		ss.AppendEvent(event)
		return nil
	}
	if ss.exec == nil {
		return ErrPostgresStoreUnavailable
	}
	wsID, err := uuid.Parse(strings.TrimSpace(event.OrganizationID))
	if err != nil || wsID == uuid.Nil {
		return fmt.Errorf("clireview: valid organization UUID is required, got %q", event.OrganizationID)
	}
	if event.ID == "" {
		event.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	ts := event.EventTimestamp
	if ts.IsZero() {
		ts = event.CreatedAt
	}
	if ts.IsZero() {
		ts = now
	}
	createdAt := event.CreatedAt
	if createdAt.IsZero() {
		createdAt = ts
	}
	payloadRaw, err := json.Marshal(event.Payload)
	if err != nil || len(payloadRaw) == 0 || string(payloadRaw) == "null" {
		payloadRaw = []byte("{}")
	}

	return ss.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO cli_session_events (
				id, workspace_id, team_id, session_id, event_type,
				branch, payload_json, event_timestamp, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
			ON CONFLICT (id) DO NOTHING
		`,
			event.ID, wsID, event.TeamID, event.SessionID, event.EventType,
			event.Branch, payloadRaw, ts, createdAt,
		)
		return execErr
	})
}

// GetEventsForOrg returns chronological events for a session scoped to the tenant workspace.
func (ss *SessionStore) GetEventsForOrg(ctx context.Context, orgID, sessionID string) []SessionEvent {
	if !ss.postgresMode {
		ss.mu.RLock()
		defer ss.mu.RUnlock()
		evs := ss.events[sessionID]
		out := make([]SessionEvent, 0, len(evs))
		for _, e := range evs {
			if orgID == "" || e.OrganizationID == orgID {
				out = append(out, e)
			}
		}
		return out
	}
	if ss.exec == nil {
		return []SessionEvent{}
	}
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return []SessionEvent{}
	}
	out := make([]SessionEvent, 0)
	_ = ss.exec.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, workspace_id::text, team_id, session_id, event_type,
			       branch, payload_json, event_timestamp, created_at
			FROM cli_session_events
			WHERE workspace_id = $1 AND session_id = $2
			ORDER BY event_timestamp ASC
		`, wsID, sessionID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var ev SessionEvent
			var payloadRaw []byte
			if sErr := rows.Scan(
				&ev.ID, &ev.OrganizationID, &ev.TeamID, &ev.SessionID,
				&ev.EventType, &ev.Branch, &payloadRaw, &ev.EventTimestamp, &ev.CreatedAt,
			); sErr != nil {
				return sErr
			}
			if len(payloadRaw) > 0 && string(payloadRaw) != "null" {
				_ = json.Unmarshal(payloadRaw, &ev.Payload)
			}
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out
}
