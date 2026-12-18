package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
)

var (
	workerDeepScanMu          sync.RWMutex
	workerDeepScanSCMResolver *apiservices.SCMContextResolver
	workerDeepScanLLMGateway  *llm.Gateway
)

func setWorkerDeepScanRuntime(scmResolver *apiservices.SCMContextResolver, gw *llm.Gateway) {
	workerDeepScanMu.Lock()
	workerDeepScanSCMResolver = scmResolver
	workerDeepScanLLMGateway = gw
	workerDeepScanMu.Unlock()
}

func handleDeepScanOutboxEvent(ctx context.Context, repo *database.Repository, payload []byte) error {
	var job apiservices.DeepScanOutboxPayload
	if err := json.Unmarshal(payload, &job); err != nil {
		return fmt.Errorf("invalid deep scan outbox payload: %w", err)
	}
	workerDeepScanMu.RLock()
	scmResolver := workerDeepScanSCMResolver
	gw := workerDeepScanLLMGateway
	workerDeepScanMu.RUnlock()

	apiservices.ExecuteDeepSecurityScan(
		ctx,
		repo,
		scmResolver,
		gw,
		job.WorkspaceID,
		job.RepositoryID,
		job.ScanID,
		job.Mode,
		job.ModelID,
		job.MaxUsd,
		job.MaxTokens,
	)
	return nil
}
