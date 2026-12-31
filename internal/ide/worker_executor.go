package ide

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/billing/ledger"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/review/noisefunnel"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
)

const (
	maxFilesPerLLMBatch    = 3
	maxDiffBytesPerBatch   = 60 * 1024
	maxSingleFileDiffBytes = 64 * 1024
	llmBatchConcurrency    = 3
)

// WorkerExecutor runs IDE diff review jobs from outbox_events / RabbitMQ and streams findings to Redis.
type WorkerExecutor struct {
	repo           *database.Repository
	cacheClient    *cache.Client
	llmGateway     *llm.Gateway
	evaluator      *rules.Evaluator
	cfg            Config
	configStore    *configengine.PostgresConfigStore
	knowledgeStore *docdiscovery.PostgresKnowledgeRepoStore
	creditLedger   *ledger.Service
	executionGate  *license.ExecutionGate
}

// WithExecutionGate attaches the workspace entitlement gate checked before running local outbox IDE reviews.
func (e *WorkerExecutor) WithExecutionGate(gate *license.ExecutionGate) *WorkerExecutor {
	e.executionGate = gate
	return e
}

// NewWorkerExecutor constructs a WorkerExecutor backed by ScanDrix's real rules evaluator and LLM gateway.
func NewWorkerExecutor(
	repo *database.Repository,
	cacheClient *cache.Client,
	llmGateway *llm.Gateway,
	evaluator *rules.Evaluator,
	cfg Config,
) *WorkerExecutor {
	exec := &WorkerExecutor{
		repo:        repo,
		cacheClient: cacheClient,
		llmGateway:  llmGateway,
		evaluator:   evaluator,
		cfg:         cfg,
	}
	if repo != nil && repo.Client() != nil {
		dbc := repo.Client()
		exec.configStore = configengine.NewPostgresConfigStore(dbc)
		exec.knowledgeStore = docdiscovery.NewPostgresKnowledgeRepoStore(dbc)
		exec.creditLedger = ledger.NewService(ledger.NewPostgresLedgerStore(dbc), ledger.NewOutboxNotifier(dbc))
	}
	return exec
}

// ExecuteOutboxPayload parses and runs an OutboxJobPayload (or wrapped ReviewTaskPayload) for ide.review.requested.
func (e *WorkerExecutor) ExecuteOutboxPayload(ctx context.Context, rawPayload []byte) error {
	var task consumer.ReviewTaskPayload
	if err := json.Unmarshal(rawPayload, &task); err == nil && len(task.IDEPayload) > 0 {
		rawPayload = task.IDEPayload
	}
	var job OutboxJobPayload
	if err := json.Unmarshal(rawPayload, &job); err != nil {
		return fmt.Errorf("invalid IDE review job payload: %w", err)
	}
	return e.ExecuteJob(ctx, job)
}

// StartLocalOutboxLoop drains pending ide.review.requested outbox jobs in monolith server mode
// with adaptive empty-queue backoff (2s active -> 10s idle) to minimize unnecessary DB polling.
func (e *WorkerExecutor) StartLocalOutboxLoop(ctx context.Context) {
	if e == nil || e.repo == nil {
		return
	}
	const (
		basePollDelay = 2 * time.Second
		maxIdleDelay  = 10 * time.Second
	)
	pollDelay := basePollDelay
	timer := time.NewTimer(basePollDelay)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			events, err := e.repo.FetchPendingIDEOutboxEvents(ctx, 10)
			if err != nil || len(events) == 0 {
				pollDelay = min(pollDelay*2, maxIdleDelay)
				timer.Reset(pollDelay)
				continue
			}
			pollDelay = basePollDelay
			for _, evt := range events {
				if e.executionGate != nil && evt.WorkspaceID != uuid.Nil {
					if decision := e.executionGate.CheckExecution(ctx, evt.WorkspaceID, ""); !decision.Allowed {
						_ = e.repo.MarkOutboxEventFailed(ctx, evt.ID, decision.Message)
						continue
					}
				}
				if runErr := e.ExecuteOutboxPayload(ctx, evt.Payload); runErr != nil {
					_ = e.repo.MarkOutboxEventFailed(ctx, evt.ID, runErr.Error())
				} else {
					_ = e.repo.MarkOutboxEventPublished(ctx, evt.ID)
				}
			}
			timer.Reset(pollDelay)
		}
	}
}

// ExecuteJob runs deterministic rules + batched LLM synthesis on the uploaded local diff and streams findings incrementally.
func (e *WorkerExecutor) ExecuteJob(ctx context.Context, job OutboxJobPayload) error {
	start := time.Now()
	reviewUUID, err := uuid.Parse(job.ReviewID)
	if err != nil {
		return fmt.Errorf("invalid IDE review_id %q: %w", job.ReviewID, err)
	}
	wsUUID, err := uuid.Parse(job.WorkspaceID)
	if err != nil {
		return fmt.Errorf("invalid IDE workspace_id %q: %w", job.WorkspaceID, err)
	}

	rdb := e.redisClient()
	if IsStreamCancelled(ctx, rdb, job.ReviewID) {
		return nil
	}

	if e.repo != nil {
		_ = e.repo.UpdateIDEReviewState(ctx, wsUUID, reviewUUID, "PROCESSING", 0, 0, "")
	}
	totalFiles := len(job.Request.Files)
	e.publishProgress(ctx, rdb, job.ReviewID, "parsing", fmt.Sprintf("Parsing %d changed file(s)...", totalFiles), 0, totalFiles)

	fileByPath := make(map[string]ReviewFile, totalFiles)
	var reviewableFiles []ReviewFile
	var combinedDiff strings.Builder
	for _, f := range job.Request.Files {
		fileByPath[f.Path] = f
		if strings.TrimSpace(f.Diff) != "" {
			reviewableFiles = append(reviewableFiles, f)
			combinedDiff.WriteString(f.Diff)
			if !strings.HasSuffix(f.Diff, "\n") {
				combinedDiff.WriteByte('\n')
			}
		}
	}

	rawDiff := combinedDiff.String()
	var patches []*diff.FilePatch
	if strings.TrimSpace(rawDiff) != "" {
		parsed, parseErr := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
		if parseErr != nil {
			errMsg := "Failed parsing unified diff: " + parseErr.Error()
			e.failJob(ctx, rdb, wsUUID, reviewUUID, errMsg, 0, 0)
			return fmt.Errorf("ide diff parse failed: %w", parseErr)
		}
		patches = parsed
	}

	var mu sync.Mutex
	var allFindings []database.IDEFindingRecord
	seenKeys := make(map[string]bool)

	addAndPublishFinding := func(rec database.IDEFindingRecord) {
		mu.Lock()
		defer mu.Unlock()
		key := findingDedupKey(rec.FilePath, rec.StartLine, rec.Title)
		if seenKeys[key] {
			return
		}
		seenKeys[key] = true
		allFindings = append(allFindings, rec)
		e.publishFinding(ctx, rdb, job.ReviewID, rec)
	}

	// 1. Deterministic rules engine pass
	if e.evaluator != nil && len(patches) > 0 {
		e.publishProgress(ctx, rdb, job.ReviewID, "static_rules", "Running deterministic rules and pattern checks...", 0, totalFiles)
		ruleFindings := e.evaluator.EvaluatePatches(reviewUUID, wsUUID, patches)
		var ruleRecords []database.IDEFindingRecord
		for _, rf := range ruleFindings {
			normPath := normalizeFindingFilePath(rf.FilePath)
			src, ok := fileByPath[normPath]
			if !ok || !isSafeRelativeRepoPath(normPath) {
				continue
			}
			rf.FilePath = normPath
			ruleRecords = append(ruleRecords, buildFindingFromRule(reviewUUID, wsUUID, rf, src))
		}
		ruleRecords = filterIDENoise(job.ReviewID, patches, ruleRecords)
		if e.repo != nil && len(ruleRecords) > 0 {
			if insErr := e.repo.InsertIDEFindings(ctx, wsUUID, ruleRecords); insErr != nil {
				errMsg := "Failed persisting rule findings."
				slog.Error("Failed persisting IDE rule findings", "review_id", job.ReviewID, "error", insErr)
				e.failJob(ctx, rdb, wsUUID, reviewUUID, errMsg, 0, 0)
				return insErr
			}
		}
		for _, rec := range ruleRecords {
			addAndPublishFinding(rec)
		}
	}

	if IsStreamCancelled(ctx, rdb, job.ReviewID) {
		return nil
	}

	// 2. Batched per-file AI synthesis pass via ScanDrix LLM Gateway
	var lastBatchErrMsg string
	var failedBatches int
	var succeededBatches int
	var failedFiles []string
	var persistErr error
	reservedUnits := int64(0)
	if e.llmGateway == nil {
		e.publishWarning(ctx, rdb, job.ReviewID, "AI LLM gateway is not configured; returning deterministic rule findings only.")
	} else if len(reviewableFiles) > 0 {
		batches := buildReviewBatches(reviewableFiles, maxFilesPerLLMBatch, maxDiffBytesPerBatch)
		customRulesPrompt := buildCustomRulesPrompt(job.Request)
		reservedUnits = e.persistIDESnapshotAndReserve(ctx, wsUUID, reviewUUID, patches, &customRulesPrompt)
		contextTitle := buildIDEContextTitle(job.Request)

		baseReq := llm.ReviewRequest{
			WorkspaceID:           wsUUID,
			RepoNamespace:         job.Request.RepoRemote,
			PullTitle:             contextTitle,
			UntrustedRepoGuidance: customRulesPrompt,
		}
		if sovErr := e.populateBYOKAndSovereignty(ctx, wsUUID, &baseReq); sovErr != nil {
			slog.Error("IDE review blocked: failed loading/enforcing data sovereignty policy",
				"review_id", job.ReviewID,
				"workspace_id", wsUUID,
				"error", sovErr,
			)
			e.failJob(ctx, rdb, wsUUID, reviewUUID, "Data sovereignty policy could not be verified.", 0, 0)
			return sovErr
		}

		e.publishProgress(ctx, rdb, job.ReviewID, "ai_synthesis", fmt.Sprintf("Reviewing %d file(s) across %d batch(es)...", len(reviewableFiles), len(batches)), 0, totalFiles)

		sem := make(chan struct{}, llmBatchConcurrency)
		var wg sync.WaitGroup
		completedFiles := 0

		for batchIdx, batch := range batches {
			if IsStreamCancelled(ctx, rdb, job.ReviewID) {
				break
			}
			wg.Add(1)
			go func(idx int, filesBatch []ReviewFile) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				if IsStreamCancelled(ctx, rdb, job.ReviewID) || ctx.Err() != nil {
					return
				}

				batchFileSet := make(map[string]ReviewFile, len(filesBatch))
				var batchDiff strings.Builder
				for _, bf := range filesBatch {
					batchFileSet[bf.Path] = bf
					batchDiff.WriteString(bf.Diff)
					if !strings.HasSuffix(bf.Diff, "\n") {
						batchDiff.WriteByte('\n')
					}
				}

				req := baseReq
				req.DiffContent = batchDiff.String()
				aiResp, aiErr := e.llmGateway.AnalyzeDiff(ctx, req)
				if aiErr != nil {
					classified := llm.ClassifyLLMError(aiErr, 0)
					msg := classified.BuildReviewErrorMessage()
					slog.Warn("IDE AI batch synthesis failed; preserving completed batches", "review_id", job.ReviewID, "batch", idx, "error", aiErr)
					mu.Lock()
					lastBatchErrMsg = msg
					failedBatches++
					for _, bf := range filesBatch {
						failedFiles = append(failedFiles, bf.Path)
					}
					completedFiles += len(filesBatch)
					doneCount := completedFiles
					mu.Unlock()
					e.publishWarning(ctx, rdb, job.ReviewID, fmt.Sprintf("Batch %d/%d warning: %s", idx+1, len(batches), msg))
					e.publishProgress(ctx, rdb, job.ReviewID, "ai_synthesis", fmt.Sprintf("Analyzed %d/%d file(s)", doneCount, totalFiles), doneCount, totalFiles)
					return
				}

				var batchRecords []database.IDEFindingRecord
				if aiResp != nil {
					for _, cf := range aiResp.Findings {
						if IsStreamCancelled(ctx, rdb, job.ReviewID) {
							return
						}
						normPath := normalizeFindingFilePath(cf.FilePath)
						src, ok := batchFileSet[normPath]
						if !ok || !isSafeRelativeRepoPath(normPath) {
							slog.Warn("Dropping IDE LLM finding with unexpected file_path", "review_id", job.ReviewID, "file_path", cf.FilePath)
							continue
						}
						cf.FilePath = normPath
						batchRecords = append(batchRecords, buildFindingFromCandidate(reviewUUID, wsUUID, cf, src))
					}
				}
				batchRecords = filterIDENoise(job.ReviewID, patches, batchRecords)

				if e.repo != nil && len(batchRecords) > 0 {
					if insErr := e.repo.InsertIDEFindings(ctx, wsUUID, batchRecords); insErr != nil {
						slog.Error("Failed persisting IDE AI batch findings", "review_id", job.ReviewID, "batch", idx, "error", insErr)
						mu.Lock()
						if persistErr == nil {
							persistErr = insErr
						}
						mu.Unlock()
						return
					}
				}
				for _, rec := range batchRecords {
					if IsStreamCancelled(ctx, rdb, job.ReviewID) {
						return
					}
					addAndPublishFinding(rec)
				}

				mu.Lock()
				succeededBatches++
				completedFiles += len(filesBatch)
				doneCount := completedFiles
				mu.Unlock()
				e.publishProgress(ctx, rdb, job.ReviewID, "ai_synthesis", fmt.Sprintf("Analyzed %d/%d file(s)", doneCount, totalFiles), doneCount, totalFiles)
			}(batchIdx, batch)
		}
		wg.Wait()
	}

	if IsStreamCancelled(ctx, rdb, job.ReviewID) {
		return nil
	}

	mu.Lock()
	finalFindings := append([]database.IDEFindingRecord(nil), allFindings...)
	mu.Unlock()

	findingsCount, nitpicksCount := countFindingsAndNitpicks(finalFindings)

	if persistErr != nil {
		e.failJob(ctx, rdb, wsUUID, reviewUUID, "Failed persisting IDE findings.", findingsCount, nitpicksCount)
		return persistErr
	}

	if failedBatches > 0 && succeededBatches == 0 && len(finalFindings) == 0 {
		e.failJob(ctx, rdb, wsUUID, reviewUUID, lastBatchErrMsg, findingsCount, nitpicksCount)
		return nil
	}

	finalStatus := "COMPLETED"
	errMsg := ""
	if failedBatches > 0 {
		finalStatus = "PARTIAL"
		errMsg = lastBatchErrMsg
	} else if reservedUnits > 0 {
		// shortcut: LedgerStore has no Release method yet; only settle when all batches succeeded.
		e.settleIDEReservation(ctx, wsUUID, reviewUUID, reservedUnits)
	}

	if e.repo != nil {
		_ = e.repo.UpdateIDEReviewState(ctx, wsUUID, reviewUUID, finalStatus, findingsCount, nitpicksCount, errMsg)
	}
	e.publishProgress(ctx, rdb, job.ReviewID, "completed", "Review complete", totalFiles, totalFiles)
	_, _ = PublishStreamEvent(ctx, rdb, job.ReviewID, "complete", map[string]any{
		"review_id":      job.ReviewID,
		"status":         finalStatus,
		"findings_count": findingsCount,
		"nitpicks_count": nitpicksCount,
		"failed_files":   failedFiles,
		"duration_ms":    time.Since(start).Milliseconds(),
	}, e.cfg.StreamTTL)
	return nil
}

func truncateSingleFileDiff(raw string, maxBytes int) string {
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return raw
	}
	const notice = "\n... [truncated: exceeded 64KB single-file diff limit]\n"
	limit := maxBytes - len(notice)
	if limit <= 0 {
		return raw[:maxBytes]
	}
	cut := strings.LastIndexByte(raw[:limit], '\n')
	if cut <= 0 {
		cut = limit
	}
	return raw[:cut] + notice
}

func buildReviewBatches(files []ReviewFile, maxFiles int, maxBytes int) [][]ReviewFile {
	if len(files) == 0 {
		return nil
	}
	if maxFiles <= 0 {
		maxFiles = 1
	}
	var batches [][]ReviewFile
	var current []ReviewFile
	currentBytes := 0

	for _, f := range files {
		if len(f.Diff) > maxSingleFileDiffBytes {
			f.Diff = truncateSingleFileDiff(f.Diff, maxSingleFileDiffBytes)
		}
		diffBytes := len(f.Diff)
		if len(current) > 0 && (len(current) >= maxFiles || currentBytes+diffBytes > maxBytes) {
			batches = append(batches, current)
			current = nil
			currentBytes = 0
		}
		current = append(current, f)
		currentBytes += diffBytes
	}
	if len(current) > 0 {
		batches = append(batches, current)
	}
	return batches
}

func (e *WorkerExecutor) populateBYOKAndSovereignty(ctx context.Context, wsUUID uuid.UUID, req *llm.ReviewRequest) error {
	if e.repo == nil {
		return nil
	}
	if wsUUID == uuid.Nil {
		return fmt.Errorf("invalid workspace id for data sovereignty check")
	}
	sovParam, err := e.repo.GetOrganizationParameter(ctx, wsUUID, "data_sovereignty_config")
	if err != nil {
		return fmt.Errorf("failed loading workspace data_sovereignty_config: %w", err)
	}
	if sovParam != nil && len(sovParam.ConfigValue) > 0 {
		sovPol, polErr := llm.ParseSovereigntyPolicy(sovParam.ConfigValue)
		if polErr != nil {
			return fmt.Errorf("invalid workspace data_sovereignty_config: %w", polErr)
		}
		req.Sovereignty = sovPol
	}
	if param, err := e.repo.GetOrganizationParameter(ctx, wsUUID, "byok_config"); err == nil && param != nil {
		if migrated, err := byok.MigrateLegacyToV2(param.ConfigValue); err == nil && migrated != nil && len(migrated.Models) > 0 {
			migrated.WorkspaceID = wsUUID
			migrated.KMSRouter = e.repo.TenantKMSRouter()
			req.BYOKConfig = migrated
		}
	}
	if req.BYOKConfig == nil {
		if tok, _ := e.repo.GetDecryptedIntegrationToken(ctx, wsUUID, models.SCMProvider("anthropic")); tok != "" {
			req.BYOKAnthropicKey = tok
		}
		if tok, _ := e.repo.GetDecryptedIntegrationToken(ctx, wsUUID, models.SCMProvider("openai")); tok != "" {
			req.BYOKOpenAIKey = tok
		}
		if tok, _ := e.repo.GetDecryptedIntegrationToken(ctx, wsUUID, models.SCMProvider("gemini")); tok != "" {
			req.BYOKGeminiKey = tok
		}
		if tok, _ := e.repo.GetDecryptedIntegrationToken(ctx, wsUUID, models.SCMProvider("openrouter")); tok != "" {
			req.BYOKOpenRouterKey = tok
		}
	}
	return nil
}

func (e *WorkerExecutor) failJob(ctx context.Context, rdb *redis.Client, wsUUID, reviewUUID uuid.UUID, msg string, findingsCount, nitpicksCount int) {
	if e.repo != nil {
		_ = e.repo.UpdateIDEReviewState(ctx, wsUUID, reviewUUID, "FAILED", findingsCount, nitpicksCount, msg)
	}
	_, _ = PublishStreamEvent(ctx, rdb, reviewUUID.String(), "error", map[string]any{
		"review_id": reviewUUID.String(),
		"status":    "FAILED",
		"message":   msg,
	}, e.cfg.StreamTTL)
}

func (e *WorkerExecutor) publishProgress(ctx context.Context, rdb *redis.Client, reviewID, stage, msg string, completedFiles, totalFiles int) {
	_, _ = PublishStreamEvent(ctx, rdb, reviewID, "progress", map[string]any{
		"stage":           stage,
		"message":         msg,
		"completed_files": completedFiles,
		"total_files":     totalFiles,
	}, e.cfg.StreamTTL)
}

func (e *WorkerExecutor) publishWarning(ctx context.Context, rdb *redis.Client, reviewID, msg string) {
	_, _ = PublishStreamEvent(ctx, rdb, reviewID, "warning", map[string]any{
		"message": msg,
	}, e.cfg.StreamTTL)
}

func (e *WorkerExecutor) publishFinding(ctx context.Context, rdb *redis.Client, reviewID string, rec database.IDEFindingRecord) {
	var suggestion *StreamSuggestion
	if strings.TrimSpace(rec.SuggestedDiff) != "" && rec.BeforeHash != "" {
		suggestion = &StreamSuggestion{
			BeforeHash:  rec.BeforeHash,
			Replacement: rec.SuggestedDiff,
		}
	}
	payload := StreamFindingPayload{
		ID:           rec.ID.String(),
		ReviewID:     reviewID,
		FilePath:     rec.FilePath,
		StartLine:    rec.StartLine,
		EndLine:      rec.EndLine,
		Severity:     rec.Severity,
		Category:     rec.Category,
		IsNitpick:    rec.IsNitpick,
		Title:        rec.Title,
		BodyMarkdown: rec.BodyMarkdown,
		FixPrompt:    rec.FixPrompt,
		Suggestion:   suggestion,
		BeforeText:   rec.BeforeText,
		AfterText:    rec.AfterText,
	}
	_, _ = PublishStreamEvent(ctx, rdb, reviewID, "finding", payload, e.cfg.StreamTTL)
}

func (e *WorkerExecutor) redisClient() *redis.Client {
	if e.cacheClient == nil {
		return nil
	}
	return e.cacheClient.Raw()
}

func buildIDEContextTitle(req CreateReviewRequest) string {
	var b strings.Builder
	b.WriteString("IDE Local Review")
	if req.Branch != "" {
		b.WriteString(" (branch: ")
		b.WriteString(req.Branch)
		b.WriteString(")")
	}
	if len(req.CommitContext.TicketRefs) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(req.CommitContext.TicketRefs, ", "))
		b.WriteString("]")
	}
	if len(req.CommitContext.RecentMessages) > 0 {
		b.WriteString(" — ")
		b.WriteString(req.CommitContext.RecentMessages[0])
	}
	return b.String()
}

func buildCustomRulesPrompt(req CreateReviewRequest) string {
	var b strings.Builder
	if len(req.CommitContext.RecentMessages) > 0 {
		b.WriteString("Recent local commits:\n")
		for _, msg := range req.CommitContext.RecentMessages {
			b.WriteString("- ")
			b.WriteString(msg)
			b.WriteByte('\n')
		}
	}
	for _, rf := range req.RuleFiles {
		if strings.TrimSpace(rf.Content) == "" {
			continue
		}
		b.WriteString("\n--- Repo Rule File: ")
		b.WriteString(rf.Path)
		b.WriteString(" ---\n")
		b.WriteString(truncateString(rf.Content, 6000))
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

func filterIDENoise(reviewID string, patches []*diff.FilePatch, records []database.IDEFindingRecord) []database.IDEFindingRecord {
	if len(records) == 0 {
		return records
	}
	inputs := make([]noisefunnel.Input, 0, len(records))
	for _, rec := range records {
		cited := citedCodeFromPatches(patches, rec.FilePath, rec.StartLine, rec.EndLine)
		inputs = append(inputs, noisefunnel.Input{
			Finding: models.CodeFinding{
				ID:            rec.ID,
				ReviewID:      rec.ReviewID,
				WorkspaceID:   rec.WorkspaceID,
				FilePath:      rec.FilePath,
				StartLine:     rec.StartLine,
				EndLine:       rec.EndLine,
				Severity:      models.FindingSeverity(rec.Severity),
				Category:      rec.Category,
				Title:         rec.Title,
				Description:   rec.BodyMarkdown,
				SuggestedDiff: rec.SuggestedDiff,
				ExistingCode:  cited,
			},
			CitedCode: cited,
		})
	}

	anchor := func(f models.CodeFinding) (models.CodeFinding, bool) {
		if len(patches) == 0 {
			return f, true
		}
		return f, findingOverlapsPatchHunk(patches, f.FilePath, f.StartLine, f.EndLine)
	}

	results := noisefunnel.Process(inputs, anchor)
	keptIDs := make(map[uuid.UUID]bool, len(results))
	for _, r := range results {
		if r.Verdict == noisefunnel.VerdictDrop {
			slog.Info("IDE noise funnel dropped finding",
				"review_id", reviewID,
				"file", r.Finding.FilePath,
				"line", r.Finding.StartLine,
				"reason", string(r.Reason),
				"detail", r.Detail)
			continue
		}
		keptIDs[r.Finding.ID] = true
	}

	kept := make([]database.IDEFindingRecord, 0, len(keptIDs))
	for _, rec := range records {
		if keptIDs[rec.ID] {
			kept = append(kept, rec)
		}
	}
	if len(records) > len(kept) {
		slog.Info("IDE noise funnel summary",
			"review_id", reviewID,
			"candidates", len(records),
			"kept", len(kept),
			"dropped", len(records)-len(kept))
	}
	return kept
}

func findingOverlapsPatchHunk(patches []*diff.FilePatch, filePath string, startLine, endLine int) bool {
	if startLine <= 0 && endLine <= 0 {
		return false
	}
	if endLine < startLine {
		endLine = startLine
	}
	for _, patch := range patches {
		if patch == nil {
			continue
		}
		if patch.NewPath != filePath && patch.OldPath != filePath {
			continue
		}
		for _, hunk := range patch.Hunks {
			for _, line := range hunk.Lines {
				if line.Type == diff.LineDeletion {
					continue
				}
				if line.NewLineNo >= startLine && line.NewLineNo <= endLine {
					return true
				}
			}
		}
	}
	return false
}

func citedCodeFromPatches(patches []*diff.FilePatch, filePath string, startLine, endLine int) string {
	if startLine <= 0 || endLine <= 0 {
		return ""
	}
	lo, hi := startLine-3, endLine+3
	if lo < 1 {
		lo = 1
	}
	var lines []string
	for _, patch := range patches {
		if patch == nil || (patch.NewPath != filePath && patch.OldPath != filePath) {
			continue
		}
		for _, hunk := range patch.Hunks {
			for _, line := range hunk.Lines {
				if line.Type == diff.LineDeletion || line.NewLineNo < lo || line.NewLineNo > hi {
					continue
				}
				lines = append(lines, line.Content)
				if len(lines) >= 80 {
					return strings.Join(lines, "\n")
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

func normalizeFindingFilePath(raw string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	norm = strings.TrimPrefix(norm, "a/")
	norm = strings.TrimPrefix(norm, "b/")
	return norm
}

func sanitizeSuggestionReplacement(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "```") ||
		strings.HasPrefix(trimmed, "diff --git ") ||
		strings.HasPrefix(trimmed, "--- ") ||
		strings.HasPrefix(trimmed, "+++ ") ||
		strings.HasPrefix(trimmed, "@@ ") {
		return ""
	}
	return raw
}

func buildFindingFromRule(reviewID, wsID uuid.UUID, f models.CodeFinding, src ReviewFile) database.IDEFindingRecord {
	startLine := maxInt(f.StartLine, 1)
	endLine := maxInt(f.EndLine, startLine)
	sev := strings.ToUpper(string(f.Severity))
	if sev == "" {
		sev = "MEDIUM"
	}
	isNitpick := sev == "LOW" || sev == "INFO"
	body := formatBodyMarkdown(f.Title, f.Description, f.Remediation, "")
	replacement := sanitizeSuggestionReplacement(f.SuggestedDiff)
	targetHash := extractLinesHash(src.AfterSnippet, startLine, endLine, f.ExistingCode)
	return database.IDEFindingRecord{
		ID:            uuid.New(),
		ReviewID:      reviewID,
		WorkspaceID:   wsID,
		FilePath:      f.FilePath,
		StartLine:     startLine,
		EndLine:       endLine,
		Severity:      sev,
		Category:      defaultCategory(f.Category),
		IsNitpick:     isNitpick,
		Title:         f.Title,
		BodyMarkdown:  body,
		FixPrompt:     buildFixPrompt(f.FilePath, startLine, endLine, f.Title, f.Description, f.Remediation),
		SuggestedDiff: replacement,
		BeforeHash:    targetHash,
		BeforeText:    src.BeforeSnippet,
		AfterText:     src.AfterSnippet,
		Status:        "OPEN",
	}
}

func buildFindingFromCandidate(reviewID, wsID uuid.UUID, cf llm.CandidateFindingJSON, src ReviewFile) database.IDEFindingRecord {
	startLine := maxInt(cf.StartLine, 1)
	endLine := maxInt(cf.EndLine, startLine)
	sev := normalizeSeverity(cf.Severity)
	cat := defaultCategory(cf.Category)
	isNitpick := !cf.Blocking && (sev == "LOW" || sev == "INFO" || strings.Contains(strings.ToLower(cat), "style") || strings.Contains(strings.ToLower(cat), "nitpick"))

	remediation := strings.TrimSpace(cf.Remediation)
	if remediation == "" {
		remediation = strings.TrimSpace(cf.SuggestedFix)
	}
	// Match ConvertToModelFindings semantics: only SuggestedDiff carries replacement code, never prose SuggestedFix.
	replacement := sanitizeSuggestionReplacement(cf.SuggestedDiff)
	body := formatBodyMarkdown(cf.Title, cf.Description, remediation, cf.Impact)
	targetHash := extractLinesHash(src.AfterSnippet, startLine, endLine, cf.ExistingCode)

	return database.IDEFindingRecord{
		ID:            uuid.New(),
		ReviewID:      reviewID,
		WorkspaceID:   wsID,
		FilePath:      cf.FilePath,
		StartLine:     startLine,
		EndLine:       endLine,
		Severity:      sev,
		Category:      cat,
		IsNitpick:     isNitpick,
		Title:         cf.Title,
		BodyMarkdown:  body,
		FixPrompt:     buildFixPrompt(cf.FilePath, startLine, endLine, cf.Title, cf.Description, remediation),
		SuggestedDiff: replacement,
		BeforeHash:    targetHash,
		BeforeText:    src.BeforeSnippet,
		AfterText:     src.AfterSnippet,
		Status:        "OPEN",
	}
}

func normalizeSeverity(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "CRITICAL":
		return "CRITICAL"
	case "HIGH", "MAJOR":
		return "HIGH"
	case "MEDIUM", "MINOR":
		return "MEDIUM"
	case "LOW", "TRIVIAL":
		return "LOW"
	case "INFO":
		return "INFO"
	default:
		return "MEDIUM"
	}
}

func defaultCategory(cat string) string {
	if strings.TrimSpace(cat) == "" {
		return "Code Quality"
	}
	return strings.TrimSpace(cat)
}

func formatBodyMarkdown(title, desc, remediation, impact string) string {
	var b strings.Builder
	if title != "" {
		b.WriteString("**")
		b.WriteString(title)
		b.WriteString("**\n\n")
	}
	if desc != "" {
		b.WriteString(desc)
		b.WriteString("\n\n")
	}
	if impact != "" {
		b.WriteString("**Impact:** ")
		b.WriteString(impact)
		b.WriteString("\n\n")
	}
	if remediation != "" {
		b.WriteString("**Suggested Fix:**\n")
		b.WriteString(remediation)
	}
	return strings.TrimSpace(b.String())
}

func buildFixPrompt(filePath string, startLine, endLine int, title, desc, remediation string) string {
	return fmt.Sprintf(
		"Fix the following ScanDrix review finding in `%s` (lines %d-%d):\n\nIssue: %s\nDetails: %s\nGuidance: %s\n\nApply a minimal, clean fix preserving existing behavior and tests.",
		filePath, startLine, endLine, title, desc, remediation,
	)
}

func extractLinesHash(fullText string, startLine, endLine int, fallbackText string) string {
	target := fallbackText
	if fullText != "" && startLine >= 1 {
		lines := strings.Split(strings.ReplaceAll(fullText, "\r\n", "\n"), "\n")
		if startLine <= len(lines) {
			endIdx := endLine
			if endIdx > len(lines) {
				endIdx = len(lines)
			}
			if endIdx >= startLine {
				target = strings.Join(lines[startLine-1:endIdx], "\n")
			}
		}
	}
	if target == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.ReplaceAll(target, "\r\n", "\n")))
	return hex.EncodeToString(sum[:])
}

func findingDedupKey(path string, line int, title string) string {
	return fmt.Sprintf("%s:%d:%s", path, line, strings.ToLower(strings.TrimSpace(title)))
}

func countFindingsAndNitpicks(items []database.IDEFindingRecord) (int, int) {
	findingsCount := 0
	nitpicksCount := 0
	for _, item := range items {
		if item.IsNitpick {
			nitpicksCount++
		} else {
			findingsCount++
		}
	}
	return findingsCount, nitpicksCount
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (e *WorkerExecutor) persistIDESnapshotAndReserve(
	ctx context.Context,
	wsUUID, reviewUUID uuid.UUID,
	patches []*diff.FilePatch,
	customRulesPrompt *string,
) int64 {
	if e == nil || wsUUID == uuid.Nil {
		return 0
	}
	if e.configStore != nil {
		parser := configengine.NewInRepoConfigParser()
		inRepoCfg, _, _, _ := parser.ExtractFromPatches(patches)
		resolver := configengine.NewCascadeResolver(nil, parser)
		if snap, err := resolver.ResolveSevenStep(ctx, configengine.SevenStepResolveInput{
			WorkspaceID:  wsUUID,
			IDEReviewID:  &reviewUUID,
			InRepoConfig: inRepoCfg,
		}); err == nil {
			_ = e.configStore.SaveConfigSnapshot(ctx, configengine.BuildConfigSnapshot(wsUUID, nil, nil, &reviewUUID, snap, "", ""))
		}
	}
	if e.knowledgeStore != nil && customRulesPrompt != nil {
		// Fail closed to public-repo visibility firewall so private doc chunks never attach to IDE prompts
		// unless explicitly allowed via verified private repo linkage.
		if chunks, err := e.knowledgeStore.QueryKnowledgeChunks(ctx, wsUUID, docdiscovery.KnowledgeChunkQuery{
			TargetRepoIsPublic: true,
			Limit:              4,
		}); err == nil && len(chunks) > 0 {
			var sb strings.Builder
			if strings.TrimSpace(*customRulesPrompt) != "" {
				sb.WriteString(*customRulesPrompt)
				sb.WriteString("\n\n")
			}
			sb.WriteString("### Workspace Public Knowledge Context\n")
			for _, c := range chunks {
				sb.WriteString("- [")
				sb.WriteString(c.FilePath)
				sb.WriteString("] ")
				snippet := strings.TrimSpace(c.Content)
				if len([]rune(snippet)) > 800 {
					snippet = truncateString(snippet, 800) + "..."
				}
				sb.WriteString(snippet)
				sb.WriteByte('\n')
			}
			*customRulesPrompt = sb.String()
		}
	}
	if e.creditLedger != nil && e.repo != nil && e.repo.Client() != nil {
		var hasRow bool
		_ = e.repo.Client().ExecWithTenant(ctx, wsUUID, func(tx pgx.Tx) error {
			var one int
			if tx.QueryRow(ctx, `SELECT 1 FROM public.workspace_credit_balances WHERE workspace_id = $1`, wsUUID).Scan(&one) == nil {
				hasRow = true
			}
			return nil
		})
		if hasRow {
			units := int64(maxInt(1, len(patches)))
			_, _, err := e.creditLedger.Reserve(ctx, ledger.ReserveRequest{
				WorkspaceID:    wsUUID,
				ReservationID:  reviewUUID,
				IdempotencyKey: "ide-reserve:" + reviewUUID.String(),
				Operation:      ledger.OpIDECLIReview,
				EstimatedUnits: units,
			})
			if err == nil {
				return units
			}
		}
	}
	return 0
}

func (e *WorkerExecutor) settleIDEReservation(ctx context.Context, wsUUID, reviewUUID uuid.UUID, units int64) {
	if e == nil || e.creditLedger == nil || units <= 0 {
		return
	}
	_, _, _ = e.creditLedger.Settle(ctx, ledger.SettleRequest{
		WorkspaceID:    wsUUID,
		ReservationID:  reviewUUID,
		IdempotencyKey: "ide-settle:" + reviewUUID.String(),
		Operation:      ledger.OpIDECLIReview,
		ActualUnits:    units,
	})
}
