package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// GateStore persists pre-merge gate evaluations under tenant RLS.
type GateStore interface {
	SaveGateEvaluations(ctx context.Context, wsID uuid.UUID, checks []GateCheckResult) error
	ListGateEvaluations(ctx context.Context, wsID uuid.UUID, repoID string, pullNumber int) ([]GateCheckResult, error)
}

// PgGateStore stores review_gate_evaluations in PostgreSQL inside WithTenantTx.
type PgGateStore struct {
	client *database.Client
}

// NewPgGateStore builds a PostgreSQL-backed GateStore.
func NewPgGateStore(client *database.Client) *PgGateStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PgGateStore{client: client}
}

func (s *PgGateStore) SaveGateEvaluations(ctx context.Context, wsID uuid.UUID, checks []GateCheckResult) error {
	if s == nil || s.client == nil || s.client.Pool == nil || len(checks) == 0 {
		return nil
	}
	if wsID == uuid.Nil {
		return errors.New("workspace_id is required to save gate evaluations")
	}

	return s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		for _, chk := range checks {
			id := chk.ID
			if id == uuid.Nil {
				id = uuid.New()
			}
			metricsJSON, err := json.Marshal(chk.Metrics)
			if err != nil {
				metricsJSON = []byte("{}")
			}
			_, execErr := tx.Exec(ctx, `
				INSERT INTO public.review_gate_evaluations (
					id, workspace_id, repository_id, pull_number, head_sha,
					gate_name, mode, status, reason, metrics_json, evaluated_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11)
			`, id, wsID, strings.TrimSpace(chk.RepoID), chk.PullNumber, chk.HeadSHA,
				chk.GateName, string(chk.Mode), string(chk.Status), chk.Reason, string(metricsJSON), chk.EvaluatedAt)
			if execErr != nil {
				return fmt.Errorf("insert gate evaluation %s: %w", chk.GateName, execErr)
			}
		}
		return nil
	})
}

func (s *PgGateStore) ListGateEvaluations(ctx context.Context, wsID uuid.UUID, repoID string, pullNumber int) ([]GateCheckResult, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	if wsID == uuid.Nil {
		return nil, errors.New("workspace_id is required to list gate evaluations")
	}
	var out []GateCheckResult
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, head_sha,
			       gate_name, mode, status, reason, metrics_json, evaluated_at
			FROM public.review_gate_evaluations
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			ORDER BY evaluated_at DESC
			LIMIT 100
		`, wsID, strings.TrimSpace(repoID), pullNumber)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				r          GateCheckResult
				modeStr    string
				statusStr  string
				metricsRaw []byte
			)
			if scanErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.RepoID, &r.PullNumber, &r.HeadSHA,
				&r.GateName, &modeStr, &statusStr, &r.Reason, &metricsRaw, &r.EvaluatedAt); scanErr != nil {
				return scanErr
			}
			r.Mode = GateMode(modeStr)
			r.Status = GateStatus(statusStr)
			if len(metricsRaw) > 0 {
				_ = json.Unmarshal(metricsRaw, &r.Metrics)
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// MemGateStore provides a thread-safe in-memory GateStore for unit tests.
type MemGateStore struct {
	mu    sync.RWMutex
	items []GateCheckResult
}

func NewMemGateStore() *MemGateStore {
	return &MemGateStore{}
}

func (m *MemGateStore) SaveGateEvaluations(_ context.Context, wsID uuid.UUID, checks []GateCheckResult) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range checks {
		c.WorkspaceID = wsID
		m.items = append(m.items, c)
	}
	return nil
}

func (m *MemGateStore) ListGateEvaluations(_ context.Context, wsID uuid.UUID, repoID string, pullNumber int) ([]GateCheckResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []GateCheckResult
	for i := len(m.items) - 1; i >= 0; i-- {
		c := m.items[i]
		if c.WorkspaceID == wsID && c.RepoID == strings.TrimSpace(repoID) && c.PullNumber == pullNumber {
			out = append(out, c)
		}
	}
	return out, nil
}
