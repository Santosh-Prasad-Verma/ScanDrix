package database

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	warehouse "github.com/scandrix/backend/internal/database/warehouse"
)

func TestPostgresDashboardRepository_GetFindingsBreakdown_RequiresWorkspaceID(t *testing.T) {
	repo := &Repository{client: &Client{Pool: &pgxpool.Pool{}}}
	dash := NewPostgresDashboardRepository(repo)

	_, _, _, err := dash.GetFindingsBreakdown(context.Background(), uuid.Nil, uuid.New())
	if err == nil || !strings.Contains(err.Error(), "workspace_id") {
		t.Fatalf("expected workspace_id required error, got %v", err)
	}
}

func TestPostgresEventStore_RequiresTenantAndRejectsCrossTenantBatch(t *testing.T) {
	store := warehouse.NewPostgresEventStore(&pgxpool.Pool{})
	ctx := context.Background()

	if err := store.Append(ctx, warehouse.DomainEvent{
		WorkspaceID: uuid.Nil,
		EventType:   warehouse.EventType("test"),
	}); err == nil {
		t.Fatal("expected Append to reject uuid.Nil WorkspaceID")
	}

	wsA := uuid.New()
	wsB := uuid.New()
	if err := store.AppendBatch(ctx, uuid.Nil, []warehouse.DomainEvent{{WorkspaceID: wsA}}); err == nil {
		t.Fatal("expected AppendBatch to reject uuid.Nil tenantID")
	}
	err := store.AppendBatch(ctx, wsA, []warehouse.DomainEvent{
		{WorkspaceID: wsA},
		{WorkspaceID: wsB},
	})
	if err == nil || !strings.Contains(err.Error(), "cross-tenant") {
		t.Fatalf("expected AppendBatch to reject cross-tenant event, got %v", err)
	}
}
