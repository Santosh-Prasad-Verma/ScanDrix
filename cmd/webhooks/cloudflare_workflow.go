package main

import (
	"log/slog"
	"net/http"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
)

func buildCloudflareWorkflowCallbackHandler(
	cfg *config.Config,
	repo ingestion.WorkflowOutboxInserter,
	router *failover.Router,
	logger *slog.Logger,
) http.HandlerFunc {
	return ingestion.NewCloudflareWorkflowCallbackHandler(cfg, repo, router, logger)
}
