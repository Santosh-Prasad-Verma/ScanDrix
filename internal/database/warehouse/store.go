package warehouse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EventStore manages the append-only log of domain events in-memory.
type EventStore struct {
	mu     sync.RWMutex
	events []DomainEvent
}

// NewEventStore initializes a thread-safe event ledger.
func NewEventStore() *EventStore {
	return &EventStore{
		events: make([]DomainEvent, 0),
	}
}

// Append records a new domain event atomically into the stream.
func (s *EventStore) Append(ctx context.Context, evt DomainEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	evt.Version = int64(len(s.events) + 1)
	s.events = append(s.events, evt)
	return nil
}

// AppendBatch records multiple events atomically into the stream.
func (s *EventStore) AppendBatch(ctx context.Context, evts []DomainEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range evts {
		evts[i].Version = int64(len(s.events) + 1)
		s.events = append(s.events, evts[i])
	}
	return nil
}

// LoadStream returns all events associated with a specific aggregate in chronological order.
func (s *EventStore) LoadStream(ctx context.Context, aggID uuid.UUID) ([]DomainEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var stream []DomainEvent
	for _, e := range s.events {
		if e.AggregateID == aggID {
			stream = append(stream, e)
		}
	}
	return stream, nil
}

// QueryEvents filters events matching the criteria for compliance audits and analytics.
func (s *EventStore) QueryEvents(ctx context.Context, filter EventFilter) ([]DomainEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var results []DomainEvent
	typeSet := make(map[EventType]bool)
	for _, t := range filter.EventTypes {
		typeSet[t] = true
	}

	for _, e := range s.events {
		if filter.WorkspaceID != uuid.Nil && e.WorkspaceID != filter.WorkspaceID {
			continue
		}
		if filter.AggregateID != nil && e.AggregateID != *filter.AggregateID {
			continue
		}
		if filter.AggregateType != "" && e.AggregateType != filter.AggregateType {
			continue
		}
		if len(typeSet) > 0 && !typeSet[e.EventType] {
			continue
		}
		if filter.Since != nil && e.OccurredAt.Before(*filter.Since) {
			continue
		}
		if filter.Until != nil && e.OccurredAt.After(*filter.Until) {
			continue
		}

		results = append(results, e)
		if filter.Limit > 0 && len(results) >= filter.Limit {
			break
		}
	}

	return results, nil
}

// PostgresEventStore persists domain events into the PostgreSQL warehouse_domain_events table.
type PostgresEventStore struct {
	pool *pgxpool.Pool
}

// NewPostgresEventStore creates a PostgreSQL-backed event store.
func NewPostgresEventStore(pool *pgxpool.Pool) *PostgresEventStore {
	return &PostgresEventStore{pool: pool}
}

func (s *PostgresEventStore) execWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(pgx.Tx) error) error {
	if tenantID == uuid.Nil {
		return errors.New("tenant workspace ID is required for warehouse event store")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin warehouse event tx: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_tenant_id', $1, true)", tenantID.String()); err != nil {
		_ = tx.Rollback(ctx)
		return fmt.Errorf("set warehouse tenant RLS context: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit warehouse event tx: %w", err)
	}
	return nil
}

func buildEventMetadata(evt DomainEvent) []byte {
	meta := make(map[string]string, 2)
	if evt.ActorID != uuid.Nil {
		meta["actor_id"] = evt.ActorID.String()
	}
	if strings.TrimSpace(evt.ActorEmail) != "" {
		meta["actor_email"] = strings.TrimSpace(evt.ActorEmail)
	}
	if len(meta) == 0 {
		return []byte("{}")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return []byte("{}")
	}
	return raw
}

func scanDomainEvent(rows pgx.Rows) (DomainEvent, error) {
	var evt DomainEvent
	var evtType string
	var metaRaw []byte
	if err := rows.Scan(
		&evt.EventID, &evt.WorkspaceID, &evt.AggregateID, &evt.AggregateType,
		&evtType, &evt.Version, &evt.Payload, &metaRaw, &evt.OccurredAt,
	); err != nil {
		return DomainEvent{}, err
	}
	evt.EventType = EventType(evtType)
	if len(metaRaw) > 0 {
		var meta map[string]string
		if json.Unmarshal(metaRaw, &meta) == nil {
			if rawID := meta["actor_id"]; rawID != "" {
				if parsed, err := uuid.Parse(rawID); err == nil {
					evt.ActorID = parsed
				}
			}
			evt.ActorEmail = meta["actor_email"]
		}
	}
	return evt, nil
}

// Append persists a domain event into the PostgreSQL database idempotently under tenant RLS.
func (s *PostgresEventStore) Append(ctx context.Context, evt DomainEvent) error {
	if s.pool == nil {
		return nil
	}
	if evt.WorkspaceID == uuid.Nil {
		return errors.New("workspace_id is required when appending warehouse domain event")
	}

	query := `
		INSERT INTO warehouse_domain_events (
			id, workspace_id, aggregate_id, aggregate_type, event_type, version, payload, metadata, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (id) DO NOTHING
	`
	now := time.Now().UTC()
	if evt.EventID == uuid.Nil {
		evt.EventID = uuid.New()
	}
	if evt.OccurredAt.IsZero() {
		evt.OccurredAt = now
	}
	metaJSON := buildEventMetadata(evt)

	return s.execWithTenant(ctx, evt.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query,
			evt.EventID, evt.WorkspaceID, evt.AggregateID, evt.AggregateType,
			string(evt.EventType), evt.Version, evt.Payload, metaJSON, evt.OccurredAt, now,
		)
		if err != nil {
			return fmt.Errorf("failed to persist domain event to warehouse: %w", err)
		}
		return nil
	})
}

// AppendBatch stores multiple events atomically and idempotently under tenant RLS.
func (s *PostgresEventStore) AppendBatch(ctx context.Context, tenantID uuid.UUID, evts []DomainEvent) error {
	if s.pool == nil || len(evts) == 0 {
		return nil
	}
	if tenantID == uuid.Nil {
		return errors.New("tenantID is required when appending warehouse domain event batch")
	}
	for i, evt := range evts {
		if evt.WorkspaceID != tenantID {
			return fmt.Errorf("cross-tenant warehouse event rejected at index %d: event workspace %s != tenant %s", i, evt.WorkspaceID, tenantID)
		}
	}

	query := `
		INSERT INTO warehouse_domain_events (
			id, workspace_id, aggregate_id, aggregate_type, event_type, version, payload, metadata, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (id) DO NOTHING
	`

	batch := &pgx.Batch{}
	now := time.Now().UTC()
	for _, evt := range evts {
		id := evt.EventID
		if id == uuid.Nil {
			id = uuid.New()
		}
		occ := evt.OccurredAt
		if occ.IsZero() {
			occ = now
		}
		batch.Queue(query, id, evt.WorkspaceID, evt.AggregateID, evt.AggregateType, string(evt.EventType), evt.Version, evt.Payload, buildEventMetadata(evt), occ, now)
	}

	return s.execWithTenant(ctx, tenantID, func(tx pgx.Tx) error {
		br := tx.SendBatch(ctx, batch)
		defer br.Close()

		for range evts {
			if _, err := br.Exec(); err != nil {
				return fmt.Errorf("failed inserting batch warehouse event: %w", err)
			}
		}
		return nil
	})
}

// LoadStream returns all domain events for a single aggregate strictly scoped to workspaceID.
func (s *PostgresEventStore) LoadStream(ctx context.Context, workspaceID, aggID uuid.UUID) ([]DomainEvent, error) {
	if s.pool == nil {
		return nil, nil
	}
	if workspaceID == uuid.Nil || aggID == uuid.Nil {
		return nil, errors.New("workspace_id and aggregate_id are required to load warehouse event stream")
	}

	var stream []DomainEvent
	err := s.execWithTenant(ctx, workspaceID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, workspace_id, aggregate_id, aggregate_type, event_type, version, payload, metadata, occurred_at
			FROM warehouse_domain_events
			WHERE workspace_id = $1 AND aggregate_id = $2
			ORDER BY occurred_at ASC, version ASC, id ASC
		`, workspaceID, aggID)
		if qErr != nil {
			return fmt.Errorf("failed loading warehouse event stream: %w", qErr)
		}
		defer rows.Close()

		for rows.Next() {
			evt, scanErr := scanDomainEvent(rows)
			if scanErr != nil {
				return fmt.Errorf("failed scanning warehouse event: %w", scanErr)
			}
			stream = append(stream, evt)
		}
		return rows.Err()
	})
	return stream, err
}

// QueryEvents returns filtered domain events strictly scoped to filter.WorkspaceID.
func (s *PostgresEventStore) QueryEvents(ctx context.Context, filter EventFilter) ([]DomainEvent, error) {
	if s.pool == nil {
		return nil, nil
	}
	if filter.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required to query warehouse events")
	}

	clauses := []string{"workspace_id = $1"}
	args := []any{filter.WorkspaceID}
	argIdx := 2

	if filter.AggregateID != nil && *filter.AggregateID != uuid.Nil {
		clauses = append(clauses, fmt.Sprintf("aggregate_id = $%d", argIdx))
		args = append(args, *filter.AggregateID)
		argIdx++
	}
	if strings.TrimSpace(filter.AggregateType) != "" {
		clauses = append(clauses, fmt.Sprintf("aggregate_type = $%d", argIdx))
		args = append(args, strings.TrimSpace(filter.AggregateType))
		argIdx++
	}
	if len(filter.EventTypes) > 0 {
		types := make([]string, len(filter.EventTypes))
		for i, t := range filter.EventTypes {
			types[i] = string(t)
		}
		clauses = append(clauses, fmt.Sprintf("event_type = ANY($%d)", argIdx))
		args = append(args, types)
		argIdx++
	}
	if filter.Since != nil {
		clauses = append(clauses, fmt.Sprintf("occurred_at >= $%d", argIdx))
		args = append(args, filter.Since.UTC())
		argIdx++
	}
	if filter.Until != nil {
		clauses = append(clauses, fmt.Sprintf("occurred_at <= $%d", argIdx))
		args = append(args, filter.Until.UTC())
		argIdx++
	}

	limit := filter.Limit
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	args = append(args, limit)

	sql := fmt.Sprintf(`
		SELECT id, workspace_id, aggregate_id, aggregate_type, event_type, version, payload, metadata, occurred_at
		FROM warehouse_domain_events
		WHERE %s
		ORDER BY occurred_at ASC, version ASC, id ASC
		LIMIT $%d
	`, strings.Join(clauses, " AND "), argIdx)

	var results []DomainEvent
	err := s.execWithTenant(ctx, filter.WorkspaceID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, sql, args...)
		if qErr != nil {
			return fmt.Errorf("failed querying warehouse events: %w", qErr)
		}
		defer rows.Close()

		for rows.Next() {
			evt, scanErr := scanDomainEvent(rows)
			if scanErr != nil {
				return fmt.Errorf("failed scanning warehouse event: %w", scanErr)
			}
			results = append(results, evt)
		}
		return rows.Err()
	})
	return results, err
}
