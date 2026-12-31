package retention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/internal/database"
)

const (
	DefaultPurgeBatchSize      = 500
	defaultMaxSweepBatches     = 50
	defaultMaxImmediateBatches = 100
	// DefaultOutboxPublishedRetention keeps published outbox events 14 days for replay/audit before purging.
	DefaultOutboxPublishedRetention = 14 * 24 * time.Hour
	// DefaultInboxCompletedRetention keeps completed inbox deduplication records 30 days.
	DefaultInboxCompletedRetention = 30 * 24 * time.Hour
	// DefaultStageCheckpointRetention keeps intermediate review stage checkpoints 30 days.
	DefaultStageCheckpointRetention = 30 * 24 * time.Hour
)

// WorkspaceCacheFlusher invalidates cached workspace keys after hard deletion (satisfied by *database.Repository).
type WorkspaceCacheFlusher interface {
	FlushWorkspaceCache(ctx context.Context, wsID uuid.UUID)
}

// RetentionArtifactDeleter deletes backed object-storage artifacts (across primary + fallback rails).
type RetentionArtifactDeleter interface {
	DeleteArtifact(ctx context.Context, bucketID, fileID string) error
}

// retentionTxRunner abstracts ExecWithTenant / ExecAsSystem (satisfied directly by *database.Client).
type retentionTxRunner interface {
	ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) error
	ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error
}

// PurgeSummary reports rows and backed objects removed across tenant retention sweeps.
type PurgeSummary struct {
	ReviewArtifactsDeleted         int64 `json:"reviewArtifactsDeleted"`
	VerifyArtifactsDeleted         int64 `json:"verifyArtifactsDeleted"`
	IdempotencyKeysDeleted         int64 `json:"idempotencyKeysDeleted"`
	ZeroRetentionReviewsNull       int64 `json:"zeroRetentionReviewsNullified"`
	EmbeddingVectorsDeleted        int64 `json:"embeddingVectorsDeleted"`
	CodeChunksDeleted              int64 `json:"codeChunksDeleted"`
	CodeSymbolsDeleted             int64 `json:"codeSymbolsDeleted"`
	CodeASTNodesDeleted            int64 `json:"codeAstNodesDeleted"`
	SecurityMemoryDeleted          int64 `json:"securityMemoryDeleted"`
	IDEOAuthCodesDeleted           int64 `json:"ideOAuthCodesDeleted"`
	IDEReviewsDeleted              int64 `json:"ideReviewsDeleted"`
	StreamEventsDeleted            int64 `json:"streamEventsDeleted"`
	StorageObjectsDeleted          int64 `json:"storageObjectsDeleted"`
	SuspendedWorkspacesHardDeleted int64 `json:"suspendedWorkspacesHardDeleted"`
	OutboxPublishedDeleted         int64 `json:"outboxPublishedDeleted"`
	InboxCompletedDeleted          int64 `json:"inboxCompletedDeleted"`
	StageCheckpointsDeleted        int64 `json:"stageCheckpointsDeleted"`
	RevokedTokensDeleted           int64 `json:"revokedTokensDeleted"`
	StaleInboxReclaimed            int64 `json:"staleInboxReclaimed"`
}

// AuditRecorder logs tamper-evident retention sweep records without raw customer code.
type AuditRecorder interface {
	RecordRetentionPurge(ctx context.Context, wsID uuid.UUID, summary PurgeSummary) error
}

// Purger executes bounded batched deletions (`LIMIT 500`) across expired and zero-retention
// workspace data + backing object storage while preserving immutable audit logs and anonymous telemetry.
type Purger struct {
	client              *database.Client
	runner              retentionTxRunner
	batchSize           int
	maxSweepBatches     int
	maxImmediateBatches int
	auditor             AuditRecorder
	artifactStore       RetentionArtifactDeleter
	cacheFlusher        WorkspaceCacheFlusher
}

// NewPurger initializes the zero-retention & data-expiration sweeper.
func NewPurger(client *database.Client, auditor AuditRecorder) *Purger {
	var runner retentionTxRunner
	if client != nil && client.Pool != nil {
		runner = client
	}
	return &Purger{
		client:              client,
		runner:              runner,
		batchSize:           DefaultPurgeBatchSize,
		maxSweepBatches:     defaultMaxSweepBatches,
		maxImmediateBatches: defaultMaxImmediateBatches,
		auditor:             auditor,
	}
}

func newPurgerWithRunner(runner retentionTxRunner, auditor AuditRecorder, batchSize int) *Purger {
	if batchSize <= 0 {
		batchSize = DefaultPurgeBatchSize
	}
	return &Purger{
		runner:              runner,
		batchSize:           batchSize,
		maxSweepBatches:     defaultMaxSweepBatches,
		maxImmediateBatches: defaultMaxImmediateBatches,
		auditor:             auditor,
	}
}

// WithCacheFlusher attaches a cache invalidator invoked after a suspended workspace is hard-deleted.
func (p *Purger) WithCacheFlusher(flusher WorkspaceCacheFlusher) *Purger {
	if p == nil {
		return nil
	}
	if flusher != nil {
		v := reflect.ValueOf(flusher)
		if !(v.Kind() == reflect.Ptr && v.IsNil()) {
			p.cacheFlusher = flusher
		}
	}
	return p
}

// WithArtifactStore attaches an object storage deleter (e.g. *storage.DualRailStorage) so
// expired and zero-retention review_artifacts rows also purge backing objects on both S3 rails.
func (p *Purger) WithArtifactStore(store RetentionArtifactDeleter) *Purger {
	if p == nil {
		return nil
	}
	if store != nil {
		v := reflect.ValueOf(store)
		if !(v.Kind() == reflect.Ptr && v.IsNil()) {
			p.artifactStore = store
		}
	}
	return p
}

func collectArtifactStorageKeys(idStr, targetPath string, seen map[string]struct{}) []string {
	var keys []string
	for _, candidate := range []string{strings.TrimSpace(targetPath), strings.TrimSpace(idStr)} {
		if candidate == "" {
			continue
		}
		if _, dup := seen[candidate]; dup {
			continue
		}
		seen[candidate] = struct{}{}
		keys = append(keys, candidate)
	}
	return keys
}

func (p *Purger) deleteStorageKeys(ctx context.Context, keys []string) int64 {
	return p.deleteStorageKeysInBucket(ctx, "review-artifacts", keys)
}

func (p *Purger) deleteStorageKeysInBucket(ctx context.Context, bucket string, keys []string) int64 {
	if p == nil || p.artifactStore == nil || len(keys) == 0 {
		return 0
	}
	var deleted int64
	for _, key := range keys {
		if err := p.artifactStore.DeleteArtifact(ctx, bucket, key); err != nil {
			slog.Warn("Retention purge failed deleting object from storage rail",
				"bucket", bucket, "key", key, "error", err)
			continue
		}
		deleted++
	}
	return deleted
}

type verifyArtifactRef struct {
	ObjectKey string `json:"object_key"`
}

func collectVerifyArtifactKeys(fullKey, shortKey, screenshotsJSON, textArtifactsJSON string, seen map[string]struct{}) []string {
	var keys []string
	addKey := func(raw string) {
		k := strings.TrimSpace(raw)
		if k == "" {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	addKey(fullKey)
	addKey(shortKey)
	for _, rawJSON := range []string{screenshotsJSON, textArtifactsJSON} {
		trimmed := strings.TrimSpace(rawJSON)
		if trimmed == "" || trimmed == "[]" {
			continue
		}
		var refs []verifyArtifactRef
		if err := json.Unmarshal([]byte(trimmed), &refs); err == nil {
			for _, ref := range refs {
				addKey(ref.ObjectKey)
			}
		}
	}
	return keys
}

func purgeVerifyArtifactsTx(ctx context.Context, tx pgx.Tx, wsID *uuid.UUID, now time.Time, limit int) (int64, []string, error) {
	var tableExists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.verify_scenario_executions') IS NOT NULL`).Scan(&tableExists); err != nil {
		return 0, nil, err
	}
	if !tableExists {
		return 0, nil, nil
	}

	var rows pgx.Rows
	var err error
	if wsID != nil {
		rows, err = tx.Query(ctx, `
			WITH stale AS (
				SELECT e.id
				FROM public.verify_scenario_executions e
				WHERE e.workspace_id = $1
				ORDER BY e.created_at ASC
				LIMIT $2
			)
			DELETE FROM public.verify_scenario_executions e
			USING stale s
			WHERE e.id = s.id
			RETURNING
				COALESCE(e.full_video_key, ''),
				COALESCE(e.shortened_video_key, ''),
				COALESCE(e.screenshots_json::text, '[]'),
				COALESCE(e.text_artifacts_json::text, '[]');
		`, *wsID, limit)
	} else {
		rows, err = tx.Query(ctx, `
			WITH stale AS (
				SELECT e.id
				FROM public.verify_scenario_executions e
				JOIN public.verify_runs r ON r.id = e.run_id
				JOIN public.workspaces w ON w.id = e.workspace_id
				WHERE (
					w.zero_retention_enabled = true
					OR (w.data_retention_days > 0 AND r.created_at < ($1::timestamptz - (w.data_retention_days * interval '1 day')))
					OR (w.status = 'SUSPENDED' AND w.updated_at < ($1::timestamptz - interval '30 days'))
				)
				ORDER BY e.created_at ASC
				LIMIT $2
			)
			DELETE FROM public.verify_scenario_executions e
			USING stale s
			WHERE e.id = s.id
			RETURNING
				COALESCE(e.full_video_key, ''),
				COALESCE(e.shortened_video_key, ''),
				COALESCE(e.screenshots_json::text, '[]'),
				COALESCE(e.text_artifacts_json::text, '[]');
		`, now, limit)
	}
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()

	var deleted int64
	var keys []string
	seen := make(map[string]struct{})
	for rows.Next() {
		var fullKey, shortKey, screenshotsJSON, textJSON string
		if scanErr := rows.Scan(&fullKey, &shortKey, &screenshotsJSON, &textJSON); scanErr == nil {
			deleted++
			keys = append(keys, collectVerifyArtifactKeys(fullKey, shortKey, screenshotsJSON, textJSON, seen)...)
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return deleted, keys, rErr
	}
	return deleted, keys, nil
}

// PurgeWorkspaceImmediate strips persisted code, vector, AST, stream, and object-storage payloads
// immediately after review completion when the workspace has enabled zero_retention_enabled = true.
// It loops in bounded batches until drained (capped at maxImmediateBatches).
func (p *Purger) PurgeWorkspaceImmediate(ctx context.Context, wsID uuid.UUID) (PurgeSummary, error) {
	var sum PurgeSummary
	if p == nil || p.runner == nil || wsID == uuid.Nil {
		return sum, nil
	}

	maxBatches := p.maxImmediateBatches
	if maxBatches <= 0 {
		maxBatches = defaultMaxImmediateBatches
	}
	limit := int64(p.batchSize)
	var zeroEnabled bool
	drained := false

	for batchIdx := 0; batchIdx < maxBatches; batchIdx++ {
		if ctx.Err() != nil {
			return sum, ctx.Err()
		}

		var batchArt, batchVerify, batchRev, batchVec, batchChunks, batchSym, batchAST, batchMem, batchStream int64
		var storageKeysToDelete []string
		var verifyKeysToDelete []string
		seenKeys := make(map[string]struct{})

		err := p.runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			if qErr := tx.QueryRow(ctx, `SELECT COALESCE(zero_retention_enabled, false) FROM public.workspaces WHERE id = $1`, wsID).Scan(&zeroEnabled); qErr != nil {
				return qErr
			}
			if !zeroEnabled {
				return nil
			}

			// Delete review_artifacts rows and return candidate storage object keys to remove from both S3 rails.
			artRows, err := tx.Query(ctx, `
				WITH stale AS (
					SELECT id FROM public.review_artifacts
					WHERE workspace_id = $1
					ORDER BY created_at ASC
					LIMIT $2
				)
				DELETE FROM public.review_artifacts a
				USING stale s
				WHERE a.id = s.id
				RETURNING a.id::text, COALESCE(a.target_path, '');
			`, wsID, p.batchSize)
			if err != nil {
				return err
			}
			for artRows.Next() {
				var aid, tpath string
				if scanErr := artRows.Scan(&aid, &tpath); scanErr == nil {
					batchArt++
					storageKeysToDelete = append(storageKeysToDelete, collectArtifactStorageKeys(aid, tpath, seenKeys)...)
				}
			}
			if rErr := artRows.Err(); rErr != nil {
				artRows.Close()
				return rErr
			}
			artRows.Close()

			verifyDeleted, vKeys, vErr := purgeVerifyArtifactsTx(ctx, tx, &wsID, time.Time{}, p.batchSize)
			if vErr != nil {
				return vErr
			}
			batchVerify = verifyDeleted
			verifyKeysToDelete = append(verifyKeysToDelete, vKeys...)

			tagRev, err := tx.Exec(ctx, `
				WITH target AS (
					SELECT id FROM public.pull_request_reviews
					WHERE workspace_id = $1 AND COALESCE(summary, '') <> '[PURGED_ZERO_RETENTION]'
					ORDER BY created_at ASC
					LIMIT $2
				)
				UPDATE public.pull_request_reviews r
				SET summary = '[PURGED_ZERO_RETENTION]'
				FROM target t
				WHERE r.id = t.id
			`, wsID, p.batchSize)
			if err != nil {
				return err
			}
			batchRev = tagRev.RowsAffected()

			if tagVec, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id FROM public.drixy_embedding_vectors
					WHERE workspace_id = $1
					LIMIT $2
				)
				DELETE FROM public.drixy_embedding_vectors d
				USING stale s WHERE d.id = s.id
			`, wsID, p.batchSize); err != nil {
				return err
			} else {
				batchVec = tagVec.RowsAffected()
			}

			if tagChunks, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id FROM public.code_chunks
					WHERE workspace_id = $1
					LIMIT $2
				)
				DELETE FROM public.code_chunks c
				USING stale s WHERE c.id = s.id
			`, wsID, p.batchSize); err != nil {
				return err
			} else {
				batchChunks = tagChunks.RowsAffected()
			}

			if tagSym, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id FROM public.code_symbols
					WHERE workspace_id = $1
					LIMIT $2
				)
				DELETE FROM public.code_symbols s
				USING stale st WHERE s.id = st.id
			`, wsID, p.batchSize); err != nil {
				return err
			} else {
				batchSym = tagSym.RowsAffected()
			}

			if tagAST, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT n.id FROM public.code_ast_nodes n
					JOIN public.tracked_repositories tr ON tr.id = n.repository_id
					WHERE tr.workspace_id = $1
					LIMIT $2
				)
				DELETE FROM public.code_ast_nodes n
				USING stale st WHERE n.id = st.id
			`, wsID, p.batchSize); err != nil {
				return err
			} else {
				batchAST = tagAST.RowsAffected()
			}

			if tagMem, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id FROM public.security_memory
					WHERE workspace_id = $1
					LIMIT $2
				)
				DELETE FROM public.security_memory m
				USING stale s WHERE m.id = s.id
			`, wsID, p.batchSize); err != nil {
				return err
			} else {
				batchMem = tagMem.RowsAffected()
			}

			if tagStream, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id FROM public.review_stream_events
					WHERE organization_id = $1
					LIMIT $2
				)
				DELETE FROM public.review_stream_events e
				USING stale s WHERE e.id = s.id
			`, wsID, p.batchSize); err != nil {
				return err
			} else {
				batchStream = tagStream.RowsAffected()
			}

			return nil
		})
		if err != nil {
			return sum, fmt.Errorf("zero retention immediate purge: %w", err)
		}
		if !zeroEnabled {
			return sum, nil
		}

		sum.ReviewArtifactsDeleted += batchArt
		sum.VerifyArtifactsDeleted += batchVerify
		sum.ZeroRetentionReviewsNull += batchRev
		sum.EmbeddingVectorsDeleted += batchVec
		sum.CodeChunksDeleted += batchChunks
		sum.CodeSymbolsDeleted += batchSym
		sum.CodeASTNodesDeleted += batchAST
		sum.SecurityMemoryDeleted += batchMem
		sum.StreamEventsDeleted += batchStream
		sum.StorageObjectsDeleted += p.deleteStorageKeys(ctx, storageKeysToDelete)
		sum.StorageObjectsDeleted += p.deleteStorageKeysInBucket(ctx, "verify-artifacts", verifyKeysToDelete)

		if batchArt < limit && batchVerify < limit && batchRev < limit &&
			batchVec < limit && batchChunks < limit && batchSym < limit &&
			batchAST < limit && batchMem < limit && batchStream < limit {
			drained = true
			break
		}
	}

	if zeroEnabled && !drained {
		slog.Warn("Zero-retention immediate purge reached batch cap; rows may remain for subsequent sweep",
			"workspace_id", wsID, "max_batches", maxBatches, "batch_size", p.batchSize)
	}

	if p.auditor != nil && zeroEnabled && (sum.ReviewArtifactsDeleted > 0 || sum.VerifyArtifactsDeleted > 0 || sum.ZeroRetentionReviewsNull > 0 || sum.EmbeddingVectorsDeleted > 0 || sum.CodeChunksDeleted > 0 || sum.CodeSymbolsDeleted > 0 || sum.CodeASTNodesDeleted > 0 || sum.SecurityMemoryDeleted > 0 || sum.StreamEventsDeleted > 0 || sum.StorageObjectsDeleted > 0) {
		_ = p.auditor.RecordRetentionPurge(ctx, wsID, sum)
	}
	return sum, nil
}

type workspaceRetentionPolicy struct {
	id                    uuid.UUID
	zeroRetentionEnabled  bool
	dataRetentionDays     int
}

// SweepExpired runs bounded cross-tenant scheduled sweeps (looping in `LIMIT 500` batches up to maxSweepBatches)
// across expired idempotency keys, review_artifacts (+ dual-rail S3 deletion), vector memory, code chunks/symbols/AST,
// security memory, and realtime stream events according to each workspace's retention policy.
func (p *Purger) SweepExpired(ctx context.Context, now time.Time) (PurgeSummary, error) {
	var sum PurgeSummary
	if p == nil || p.runner == nil {
		return sum, nil
	}

	batches := p.maxSweepBatches
	if batches <= 0 {
		batches = defaultMaxSweepBatches
	}

	for batchIdx := 0; batchIdx < batches; batchIdx++ {
		if ctx.Err() != nil {
			break
		}

		var batchIdem, batchArt, batchVerifyArt, batchChunks, batchSymbols, batchAST, batchStream int64
		var batchOutbox, batchInbox, batchCheckpoints, batchRevokedTokens, batchStaleInbox int64
		var batchKeys, batchVerifyKeys []string
		seenKeys := make(map[string]struct{})

		err := p.runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			tagIdem, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT provider, delivery_id
					FROM public.webhook_idempotency_keys
					WHERE expires_at < $1
					ORDER BY expires_at ASC
					LIMIT $2
				)
				DELETE FROM public.webhook_idempotency_keys k
				USING stale s
				WHERE k.provider = s.provider AND k.delivery_id = s.delivery_id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchIdem = tagIdem.RowsAffected()

			artRows, err := tx.Query(ctx, `
				WITH stale AS (
					SELECT a.id
					FROM public.review_artifacts a
					JOIN public.workspaces w ON w.id = a.workspace_id
					WHERE (
						w.zero_retention_enabled = true
						OR (w.data_retention_days > 0 AND a.created_at < ($1::timestamptz - (w.data_retention_days * interval '1 day')))
						OR (w.status = 'SUSPENDED' AND w.updated_at < ($1::timestamptz - interval '30 days'))
					)
					ORDER BY a.created_at ASC
					LIMIT $2
				)
				DELETE FROM public.review_artifacts a
				USING stale s
				WHERE a.id = s.id
				RETURNING a.id::text, COALESCE(a.target_path, '');
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			for artRows.Next() {
				var aid, tpath string
				if scanErr := artRows.Scan(&aid, &tpath); scanErr == nil {
					batchArt++
					batchKeys = append(batchKeys, collectArtifactStorageKeys(aid, tpath, seenKeys)...)
				}
			}
			if rErr := artRows.Err(); rErr != nil {
				artRows.Close()
				return rErr
			}
			artRows.Close()

			var vErr error
			batchVerifyArt, batchVerifyKeys, vErr = purgeVerifyArtifactsTx(ctx, tx, nil, now, p.batchSize)
			if vErr != nil {
				return vErr
			}

			tagChunks, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT c.id
					FROM public.code_chunks c
					JOIN public.workspaces w ON w.id = c.workspace_id
					WHERE (
						w.zero_retention_enabled = true
						OR (w.data_retention_days > 0 AND c.updated_at < ($1::timestamptz - (w.data_retention_days * interval '1 day')))
						OR (w.status = 'SUSPENDED' AND w.updated_at < ($1::timestamptz - interval '30 days'))
					)
					ORDER BY c.updated_at ASC
					LIMIT $2
				)
				DELETE FROM public.code_chunks c
				USING stale s WHERE c.id = s.id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchChunks = tagChunks.RowsAffected()

			tagSym, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT s.id
					FROM public.code_symbols s
					JOIN public.workspaces w ON w.id = s.workspace_id
					WHERE (
						w.zero_retention_enabled = true
						OR (w.data_retention_days > 0 AND s.updated_at < ($1::timestamptz - (w.data_retention_days * interval '1 day')))
						OR (w.status = 'SUSPENDED' AND w.updated_at < ($1::timestamptz - interval '30 days'))
					)
					ORDER BY s.updated_at ASC
					LIMIT $2
				)
				DELETE FROM public.code_symbols s
				USING stale st WHERE s.id = st.id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchSymbols = tagSym.RowsAffected()

			tagAST, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT n.id
					FROM public.code_ast_nodes n
					JOIN public.tracked_repositories tr ON tr.id = n.repository_id
					JOIN public.workspaces w ON w.id = tr.workspace_id
					WHERE (
						w.zero_retention_enabled = true
						OR (w.data_retention_days > 0 AND n.updated_at < ($1::timestamptz - (w.data_retention_days * interval '1 day')))
						OR (w.status = 'SUSPENDED' AND w.updated_at < ($1::timestamptz - interval '30 days'))
					)
					ORDER BY n.updated_at ASC
					LIMIT $2
				)
				DELETE FROM public.code_ast_nodes n
				USING stale s WHERE n.id = s.id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchAST = tagAST.RowsAffected()

			tagStream, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT e.id
					FROM public.review_stream_events e
					JOIN public.workspaces w ON w.id = e.organization_id
					WHERE (
						w.zero_retention_enabled = true
						OR (w.data_retention_days > 0 AND e.created_at < ($1::timestamptz - (w.data_retention_days * interval '1 day')))
						OR (w.status = 'SUSPENDED' AND w.updated_at < ($1::timestamptz - interval '30 days'))
					)
					ORDER BY e.created_at ASC
					LIMIT $2
				)
				DELETE FROM public.review_stream_events e
				USING stale s WHERE e.id = s.id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchStream = tagStream.RowsAffected()

			tagOutbox, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id
					FROM public.outbox_events
					WHERE status = 'PUBLISHED'
					  AND COALESCE(published_at, created_at) < ($1::timestamptz - interval '14 days')
					ORDER BY COALESCE(published_at, created_at) ASC
					LIMIT $2
				)
				DELETE FROM public.outbox_events o
				USING stale s
				WHERE o.id = s.id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchOutbox = tagOutbox.RowsAffected()

			tagInbox, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id
					FROM public.inbox_records
					WHERE status = 'COMPLETED'
					  AND processed_at < ($1::timestamptz - interval '30 days')
					ORDER BY processed_at ASC
					LIMIT $2
				)
				DELETE FROM public.inbox_records i
				USING stale s
				WHERE i.id = s.id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchInbox = tagInbox.RowsAffected()

			tagCheckpoints, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT tenant_id, review_id, commit_sha, stage_index
					FROM public.review_stage_checkpoints
					WHERE created_at < ($1::timestamptz - interval '30 days')
					ORDER BY created_at ASC
					LIMIT $2
				)
				DELETE FROM public.review_stage_checkpoints c
				USING stale s
				WHERE c.tenant_id = s.tenant_id
				  AND c.review_id = s.review_id
				  AND c.commit_sha = s.commit_sha
				  AND c.stage_index = s.stage_index
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchCheckpoints = tagCheckpoints.RowsAffected()

			tagRevoked, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT user_id, issued_at
					FROM public.revoked_access_tokens
					WHERE expires_at <= $1
					ORDER BY expires_at ASC
					LIMIT $2
				)
				DELETE FROM public.revoked_access_tokens r
				USING stale s
				WHERE r.user_id = s.user_id
				  AND r.issued_at = s.issued_at
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchRevokedTokens = tagRevoked.RowsAffected()

			tagStaleInbox, err := tx.Exec(ctx, `
				WITH stale AS (
					SELECT id, attempt_count
					FROM public.inbox_records
					WHERE status = 'PROCESSING'
					  AND (
					      (lease_expires_at IS NOT NULL AND lease_expires_at < ($1::timestamptz - interval '15 minutes'))
					      OR (lease_expires_at IS NULL AND processed_at < ($1::timestamptz - interval '24 hours'))
					  )
					ORDER BY COALESCE(lease_expires_at, processed_at) ASC
					LIMIT $2
				)
				UPDATE public.inbox_records i
				SET status = CASE WHEN s.attempt_count + 1 >= 5 THEN 'FAILED' ELSE 'RETRYING' END,
				    attempt_count = s.attempt_count + 1,
				    lease_expires_at = NULL,
				    last_error = CASE
				        WHEN s.attempt_count + 1 >= 5 THEN 'lease_expired_max_attempts'
				        ELSE 'lease_expired_reclaimed'
				    END,
				    processed_at = $1
				FROM stale s
				WHERE i.id = s.id
			`, now, p.batchSize)
			if err != nil {
				return err
			}
			batchStaleInbox = tagStaleInbox.RowsAffected()

			return nil
		})
		if err != nil {
			slog.Warn("Scheduled retention purge failed", "batch", batchIdx, "error", err)
			return sum, err
		}

		sum.IdempotencyKeysDeleted += batchIdem
		sum.ReviewArtifactsDeleted += batchArt
		sum.VerifyArtifactsDeleted += batchVerifyArt
		sum.CodeChunksDeleted += batchChunks
		sum.CodeSymbolsDeleted += batchSymbols
		sum.CodeASTNodesDeleted += batchAST
		sum.StreamEventsDeleted += batchStream
		sum.OutboxPublishedDeleted += batchOutbox
		sum.InboxCompletedDeleted += batchInbox
		sum.StageCheckpointsDeleted += batchCheckpoints
		sum.RevokedTokensDeleted += batchRevokedTokens
		sum.StaleInboxReclaimed += batchStaleInbox
		sum.StorageObjectsDeleted += p.deleteStorageKeys(ctx, batchKeys)
		sum.StorageObjectsDeleted += p.deleteStorageKeysInBucket(ctx, "verify-artifacts", batchVerifyKeys)

		limit := int64(p.batchSize)
		if batchIdem < limit && batchArt < limit && batchVerifyArt < limit &&
			batchChunks < limit && batchSymbols < limit && batchAST < limit &&
			batchStream < limit && batchOutbox < limit && batchInbox < limit &&
			batchCheckpoints < limit && batchRevokedTokens < limit && batchStaleInbox < limit {
			break
		}

		// Brief lock-free yield between full batches to avoid starving concurrent production writes.
		timer := time.NewTimer(15 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return sum, ctx.Err()
		case <-timer.C:
		}
	}

	if err := p.sweepIDETables(ctx, now, batches, &sum); err != nil {
		return sum, err
	}

	if err := p.sweepStrictTenantTables(ctx, now, batches, &sum); err != nil {
		return sum, err
	}

	if err := p.sweepSuspendedWorkspaces(ctx, now, batches, &sum); err != nil {
		return sum, err
	}

	return sum, nil
}

// sweepIDETables removes expired/consumed PKCE auth codes and expired IDE reviews (cascading findings & feedback).
func (p *Purger) sweepIDETables(ctx context.Context, now time.Time, maxBatches int, sum *PurgeSummary) error {
	limit := int64(p.batchSize)
	for batchIdx := 0; batchIdx < maxBatches; batchIdx++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var deletedCodes int64
		err := p.runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			tag, qErr := tx.Exec(ctx, `
				WITH expired AS (
					SELECT code_hash
					FROM public.ide_oauth_codes
					WHERE expires_at < $1::timestamptz
					   OR (consumed_at IS NOT NULL AND consumed_at < ($1::timestamptz - interval '1 hour'))
					ORDER BY expires_at ASC
					LIMIT $2
				)
				DELETE FROM public.ide_oauth_codes c
				USING expired e
				WHERE c.code_hash = e.code_hash
			`, now, p.batchSize)
			if qErr != nil {
				return qErr
			}
			deletedCodes = tag.RowsAffected()
			return nil
		})
		if err != nil {
			slog.Warn("Scheduled IDE OAuth code purge failed", "batch", batchIdx, "error", err)
			return err
		}
		sum.IDEOAuthCodesDeleted += deletedCodes
		if deletedCodes < limit {
			break
		}
	}

	for batchIdx := 0; batchIdx < maxBatches; batchIdx++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var deletedReviews int64
		err := p.runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			tag, qErr := tx.Exec(ctx, `
				WITH expired AS (
					SELECT id
					FROM public.ide_reviews
					WHERE created_at < ($1::timestamptz - interval '30 days')
					ORDER BY created_at ASC
					LIMIT $2
				)
				DELETE FROM public.ide_reviews r
				USING expired e
				WHERE r.id = e.id
			`, now, p.batchSize)
			if qErr != nil {
				return qErr
			}
			deletedReviews = tag.RowsAffected()
			return nil
		})
		if err != nil {
			slog.Warn("Scheduled IDE review purge failed", "batch", batchIdx, "error", err)
			return err
		}
		sum.IDEReviewsDeleted += deletedReviews
		if deletedReviews < limit {
			break
		}
	}
	return nil
}

func execOptionalWorkspaceDelete(ctx context.Context, tx pgx.Tx, savepoint, query string, args ...any) error {
	if _, err := tx.Exec(ctx, "SAVEPOINT "+savepoint); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		if _, rbErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+savepoint); rbErr != nil {
			return fmt.Errorf("rollback savepoint %s after %w: %v", savepoint, err, rbErr)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703") {
			if _, relErr := tx.Exec(ctx, "RELEASE SAVEPOINT "+savepoint); relErr != nil {
				return relErr
			}
			return nil
		}
		return err
	}
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+savepoint); err != nil {
		return err
	}
	return nil
}

// sweepSuspendedWorkspaces hard-deletes workspaces that have remained in SUSPENDED state
// for more than 30 days under GDPR/DPDP retention limits, strictly gated on zero remaining
// S3-backed artifact rows (review_artifacts, verify_scenario_executions), deleting
// non-cascading workspace rows explicitly before DELETE FROM public.workspaces, and
// flushing cached workspace keys post-commit when a cache flusher is configured.
func (p *Purger) sweepSuspendedWorkspaces(ctx context.Context, now time.Time, maxBatches int, sum *PurgeSummary) error {
	limit := int64(p.batchSize)
	for batchIdx := 0; batchIdx < maxBatches; batchIdx++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var deletedIDs []uuid.UUID
		err := p.runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			var verifyExists bool
			if err := tx.QueryRow(ctx, `SELECT to_regclass('public.verify_scenario_executions') IS NOT NULL`).Scan(&verifyExists); err != nil {
				return err
			}

			selectSQL := `
				SELECT w.id
				FROM public.workspaces w
				WHERE w.status = 'SUSPENDED'
				  AND w.updated_at < ($1::timestamptz - interval '30 days')
				  AND NOT EXISTS (SELECT 1 FROM public.review_artifacts a WHERE a.workspace_id = w.id)
				ORDER BY w.updated_at ASC
				LIMIT $2
			`
			if verifyExists {
				selectSQL = `
					SELECT w.id
					FROM public.workspaces w
					WHERE w.status = 'SUSPENDED'
					  AND w.updated_at < ($1::timestamptz - interval '30 days')
					  AND NOT EXISTS (SELECT 1 FROM public.review_artifacts a WHERE a.workspace_id = w.id)
					  AND NOT EXISTS (SELECT 1 FROM public.verify_scenario_executions e WHERE e.workspace_id = w.id)
					ORDER BY w.updated_at ASC
					LIMIT $2
				`
			}

			rows, err := tx.Query(ctx, selectSQL, now, p.batchSize)
			if err != nil {
				return err
			}
			var candidateIDs []uuid.UUID
			for rows.Next() {
				var id uuid.UUID
				if scanErr := rows.Scan(&id); scanErr != nil {
					rows.Close()
					return scanErr
				}
				candidateIDs = append(candidateIDs, id)
			}
			if rErr := rows.Err(); rErr != nil {
				rows.Close()
				return rErr
			}
			rows.Close()

			for _, wsID := range candidateIDs {
				wsText := wsID.String()
				nonCascadingDeletes := []struct {
					sp    string
					query string
					arg   any
				}{
					{"sp_del_drixy_rules", `DELETE FROM public.drixy_rules WHERE organization_id = $1`, wsText},
					{"sp_del_drixy_rule_likes", `DELETE FROM public.drixy_rule_likes WHERE organization_id = $1`, wsText},
					{"sp_del_agent_sessions", `DELETE FROM public.scandrix_agent_sessions WHERE organization_id = $1 OR tenant_id = $1`, wsText},
					{"sp_del_cli_auth_sessions", `DELETE FROM public.cli_auth_sessions WHERE workspace_id = $1`, wsID},
					{"sp_del_consumer_dlq", `DELETE FROM public.consumer_dead_letters WHERE workspace_id = $1`, wsID},
					{"sp_del_review_checkpoints", `DELETE FROM public.review_stage_checkpoints WHERE tenant_id = $1`, wsID},
					{"sp_del_stream_events", `DELETE FROM public.review_stream_events WHERE organization_id = $1`, wsID},
					{"sp_del_sandbox_leases", `DELETE FROM public.sandbox_leases WHERE organization_id = $1`, wsID},
					{"sp_del_stripe_events", `DELETE FROM public.stripe_webhook_events WHERE workspace_id = $1`, wsID},
				}
				for _, step := range nonCascadingDeletes {
					if delErr := execOptionalWorkspaceDelete(ctx, tx, step.sp, step.query, step.arg); delErr != nil {
						return delErr
					}
				}

				tag, delErr := tx.Exec(ctx, `DELETE FROM public.workspaces WHERE id = $1`, wsID)
				if delErr != nil {
					return delErr
				}
				if tag.RowsAffected() > 0 {
					deletedIDs = append(deletedIDs, wsID)
				}
			}
			return nil
		})
		if err != nil {
			slog.Warn("Scheduled suspended-workspace hard deletion failed", "batch", batchIdx, "error", err)
			return err
		}
		if p.cacheFlusher != nil {
			for _, wsID := range deletedIDs {
				p.cacheFlusher.FlushWorkspaceCache(ctx, wsID)
			}
		}
		sum.SuspendedWorkspacesHardDeleted += int64(len(deletedIDs))
		if int64(len(deletedIDs)) < limit {
			break
		}
	}
	return nil
}

// sweepStrictTenantTables deletes expired drixy_embedding_vectors and security_memory rows under
// per-workspace ExecWithTenant sessions, because those tables enforce strict app.current_tenant_id RLS.
func (p *Purger) sweepStrictTenantTables(ctx context.Context, now time.Time, maxBatches int, sum *PurgeSummary) error {
	var policies []workspaceRetentionPolicy
	var afterID uuid.UUID

	for page := 0; page < maxBatches; page++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var pageBatch []workspaceRetentionPolicy
		err := p.runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			rows, qErr := tx.Query(ctx, `
				SELECT id, COALESCE(zero_retention_enabled, false), COALESCE(data_retention_days, 0)
				FROM public.workspaces
				WHERE (zero_retention_enabled = true OR data_retention_days > 0)
				  AND ($1::uuid = '00000000-0000-0000-0000-000000000000'::uuid OR id > $1)
				ORDER BY id ASC
				LIMIT $2;
			`, afterID, p.batchSize)
			if qErr != nil {
				return qErr
			}
			defer rows.Close()
			for rows.Next() {
				var wp workspaceRetentionPolicy
				if scanErr := rows.Scan(&wp.id, &wp.zeroRetentionEnabled, &wp.dataRetentionDays); scanErr != nil {
					return scanErr
				}
				pageBatch = append(pageBatch, wp)
			}
			return rows.Err()
		})
		if err != nil {
			slog.Warn("Failed enumerating retention workspaces", "error", err)
			return err
		}
		policies = append(policies, pageBatch...)
		if len(pageBatch) < p.batchSize {
			break
		}
		afterID = pageBatch[len(pageBatch)-1].id
	}

	limit := int64(p.batchSize)
	for _, wp := range policies {
		for batchIdx := 0; batchIdx < maxBatches; batchIdx++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var batchVec, batchMem int64
			err := p.runner.ExecWithTenant(ctx, wp.id, func(tx pgx.Tx) error {
				tagVec, err := tx.Exec(ctx, `
					WITH stale AS (
						SELECT id
						FROM public.drixy_embedding_vectors
						WHERE workspace_id = $1
						  AND ($2::bool OR ($3::int > 0 AND created_at < ($4::timestamptz - ($3::int * interval '1 day'))))
						ORDER BY created_at ASC
						LIMIT $5
					)
					DELETE FROM public.drixy_embedding_vectors d
					USING stale s WHERE d.id = s.id
				`, wp.id, wp.zeroRetentionEnabled, wp.dataRetentionDays, now, p.batchSize)
				if err != nil {
					return err
				}
				batchVec = tagVec.RowsAffected()

				tagMem, err := tx.Exec(ctx, `
					WITH stale AS (
						SELECT id
						FROM public.security_memory
						WHERE workspace_id = $1
						  AND ($2::bool OR ($3::int > 0 AND created_at < ($4::timestamptz - ($3::int * interval '1 day'))))
						ORDER BY created_at ASC
						LIMIT $5
					)
					DELETE FROM public.security_memory m
					USING stale s WHERE m.id = s.id
				`, wp.id, wp.zeroRetentionEnabled, wp.dataRetentionDays, now, p.batchSize)
				if err != nil {
					return err
				}
				batchMem = tagMem.RowsAffected()
				return nil
			})
			if err != nil {
				slog.Warn("Scheduled strict-tenant retention purge failed", "workspace_id", wp.id, "batch", batchIdx, "error", err)
				return err
			}
			sum.EmbeddingVectorsDeleted += batchVec
			sum.SecurityMemoryDeleted += batchMem
			if batchVec < limit && batchMem < limit {
				break
			}
		}
	}
	return nil
}

// PurgeCronJob schedules periodic zero-retention & TTL expiration sweeps on worker/server nodes.
type PurgeCronJob struct {
	purger   *Purger
	interval time.Duration
}

// NewPurgeCronJob builds a cron.Job-compatible retention sweeper.
func NewPurgeCronJob(purger *Purger, interval time.Duration) *PurgeCronJob {
	if interval <= 0 {
		interval = time.Hour
	}
	return &PurgeCronJob{purger: purger, interval: interval}
}

func (j *PurgeCronJob) Name() string            { return "RetentionPurgeCron" }
func (j *PurgeCronJob) Interval() time.Duration { return j.interval }
func (j *PurgeCronJob) Run(ctx context.Context) error {
	if j == nil || j.purger == nil {
		return nil
	}
	_, err := j.purger.SweepExpired(ctx, time.Now().UTC())
	return err
}
