package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/sandbox/lease"
)

var workerWorkflowReaper atomic.Pointer[lease.SandboxLeaseReaper]

type workflowWatchdogPayload struct {
	Event       string `json:"event"`
	WorkspaceID string `json:"workspace_id"`
	RepoID      string `json:"repo_id"`
	RepoName    string `json:"repo_name"`
	HeadSHA     string `json:"head_sha"`
	Stage       string `json:"stage"`
	Email       string `json:"email"`
	ChunkSize   int    `json:"chunk_size"`
}

// handleWorkerWorkflowEvent executes durable Cloudflare Workflow callback events
// (monorepo symbol graph refresh, multi-day trial nurturing checks, and watchdog sweeps).
func handleWorkerWorkflowEvent(
	ctx context.Context,
	repo *database.Repository,
	reaper *lease.SandboxLeaseReaper,
	eventType string,
	payload []byte,
) error {
	var parsed workflowWatchdogPayload
	_ = json.Unmarshal(payload, &parsed)

	evt := strings.TrimSpace(eventType)
	if evt == "" {
		evt = strings.TrimSpace(parsed.Event)
	}
	wsID, _ := uuid.Parse(strings.TrimSpace(parsed.WorkspaceID))

	switch evt {
	case "workflow.repo_reindex":
		if repo != nil && wsID != uuid.Nil {
			repo.InvalidateWorkspaceCache(ctx, wsID, "symbol_index", "review_context")
		}
		slog.Info("Processed durable Cloudflare Workflow repo re-index callback",
			"workspace_id", parsed.WorkspaceID,
			"repo_name", parsed.RepoName,
			"head_sha", parsed.HeadSHA,
			"chunk_size", parsed.ChunkSize,
		)
	case "workflow.trial_nurturing":
		slog.Info("Processed durable Cloudflare Workflow trial nurturing stage",
			"workspace_id", parsed.WorkspaceID,
			"stage", parsed.Stage,
		)
	case "workflow.watchdog_sweep":
		if reaper != nil {
			if err := reaper.ReapExpiredLeases(ctx); err != nil {
				slog.Warn("Watchdog workflow sandbox lease reap failed", "error", err)
			}
			if err := reaper.KillIdleSandboxes(ctx); err != nil {
				slog.Warn("Watchdog workflow idle sandbox kill failed", "error", err)
			}
		}
		if repo != nil {
			if updated, err := repo.ExecuteScheduledDowngradesAndDunning(ctx); err != nil {
				slog.Warn("Watchdog workflow dunning sweep failed", "error", err)
			} else if updated > 0 {
				slog.Info("Watchdog workflow finalized dunning/downgrades", "updated", updated)
			}
		}
	}
	return nil
}
