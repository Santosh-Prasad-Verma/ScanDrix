package services

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
)

// EventTypeDeepScanRequested identifies transactional outbox events dispatched to worker pods for deep security scans.
const EventTypeDeepScanRequested = "security.deep_scan.requested"

// DeepScanOutboxPayload serializes deep scan execution parameters for durable worker processing.
type DeepScanOutboxPayload struct {
	WorkspaceID  uuid.UUID `json:"workspace_id"`
	RepositoryID uuid.UUID `json:"repository_id"`
	ScanID       uuid.UUID `json:"scan_id"`
	Mode         string    `json:"mode"`
	ModelID      *string   `json:"model_id,omitempty"`
	MaxUsd       *float64  `json:"max_usd,omitempty"`
	MaxTokens    *int64    `json:"max_tokens,omitempty"`
}

// EnqueueDeepSecurityScan persists a durable outbox event so worker pods execute long-running scans
// instead of spawning volatile API-pod goroutines (REL-004). Falls back to ExecuteDeepSecurityScan if no DB client exists.
func EnqueueDeepSecurityScan(
	ctx context.Context,
	repo *database.Repository,
	scmResolver *SCMContextResolver,
	llmGw *llm.Gateway,
	wsID, repoID, scanID uuid.UUID,
	mode string,
	modelID *string,
	maxUsd *float64,
	maxTokens *int64,
) error {
	if repo != nil && repo.Client() != nil {
		payloadBytes, err := json.Marshal(DeepScanOutboxPayload{
			WorkspaceID:  wsID,
			RepositoryID: repoID,
			ScanID:       scanID,
			Mode:         mode,
			ModelID:      modelID,
			MaxUsd:       maxUsd,
			MaxTokens:    maxTokens,
		})
		if err != nil {
			return err
		}
		if ctx == nil {
			ctx = context.Background()
		}
		return repo.InsertOutboxEvent(ctx, &models.OutboxRecord{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte(EventTypeDeepScanRequested+":"+scanID.String())),
			WorkspaceID: wsID,
			EventType:   EventTypeDeepScanRequested,
			Payload:     payloadBytes,
			Status:      "pending",
			CreatedAt:   time.Now().UTC(),
		})
	}
	go ExecuteDeepSecurityScan(context.Background(), repo, scmResolver, llmGw, wsID, repoID, scanID, mode, modelID, maxUsd, maxTokens)
	return nil
}

var (
	// ErrScanDispatcherDraining indicates shutdown is in progress and no new scans are accepted.
	ErrScanDispatcherDraining = errors.New("deep scan dispatcher is draining")
	// ErrScanQueueFull indicates bounded queue capacity has been saturated.
	ErrScanQueueFull = errors.New("deep scan execution queue saturated")
)

// DeepScanDispatcher bounds Deep Scan concurrency, passes the live LLM gateway,
// and coordinates graceful shutdown draining across REST v1/v2 and MCP triggers.
type DeepScanDispatcher struct {
	repo        *database.Repository
	scmResolver *SCMContextResolver
	llmGw       *llm.Gateway

	queueSem chan struct{}
	execSem  chan struct{}

	mu       sync.Mutex
	draining bool
	baseCtx  context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// NewDeepScanDispatcher constructs a bounded, drainable Deep Scan job dispatcher.
func NewDeepScanDispatcher(
	repo *database.Repository,
	scmResolver *SCMContextResolver,
	llmGw *llm.Gateway,
	maxConcurrent, maxQueued int,
) *DeepScanDispatcher {
	if maxConcurrent <= 0 {
		maxConcurrent = 2
	}
	if maxQueued <= 0 {
		maxQueued = 16
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &DeepScanDispatcher{
		repo:        repo,
		scmResolver: scmResolver,
		llmGw:       llmGw,
		queueSem:    make(chan struct{}, maxConcurrent+maxQueued),
		execSem:     make(chan struct{}, maxConcurrent),
		baseCtx:     ctx,
		cancel:      cancel,
	}
}

// Submit enqueues an asynchronous Deep Scan execution tracked by the WaitGroup and semaphores.
func (d *DeepScanDispatcher) Submit(
	wsID, repoID, scanID uuid.UUID,
	mode string,
	modelID *string,
	maxUsd *float64,
	maxTokens *int64,
) error {
	if d == nil {
		return errors.New("scan dispatcher unavailable")
	}
	// When a transactional outbox database is connected, offload long-running deep scans durably to worker pods (REL-004).
	if d.repo != nil && d.repo.Client() != nil {
		return EnqueueDeepSecurityScan(d.baseCtx, d.repo, d.scmResolver, d.llmGw, wsID, repoID, scanID, mode, modelID, maxUsd, maxTokens)
	}
	d.mu.Lock()
	if d.draining {
		d.mu.Unlock()
		return ErrScanDispatcherDraining
	}
	select {
	case d.queueSem <- struct{}{}:
	default:
		d.mu.Unlock()
		return ErrScanQueueFull
	}
	d.wg.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.wg.Done()
		defer func() { <-d.queueSem }()

		select {
		case d.execSem <- struct{}{}:
			defer func() { <-d.execSem }()
		case <-d.baseCtx.Done():
			return
		}

		slog.Debug("Executing bounded deep security scan", "scan_id", scanID, "workspace_id", wsID, "has_llm_gw", d.llmGw != nil)
		ExecuteDeepSecurityScan(d.baseCtx, d.repo, d.scmResolver, d.llmGw, wsID, repoID, scanID, mode, modelID, maxUsd, maxTokens)
	}()
	return nil
}

// Drain stops accepting new scans and waits until in-flight scans finish or ctx expires.
func (d *DeepScanDispatcher) Drain(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	d.draining = true
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		d.cancel()
		return nil
	case <-ctx.Done():
		d.cancel()
		<-done
		return ctx.Err()
	}
}
