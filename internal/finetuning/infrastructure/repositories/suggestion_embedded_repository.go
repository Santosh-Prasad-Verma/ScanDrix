// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Fine-Tuning Subsystem
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package repositories

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	suggestionembedded "github.com/scandrix/backend/internal/finetuning/domain/suggestion_embedded"
)

const (
	suggestionEntityType    = "SUGGESTION"
	suggestionEmbeddingModel = "drixy-suggestion-embed"
	pgVectorDimension       = 1536
)

var (
	ErrSuggestionNotFound      = errors.New("suggestion embedding not found")
	ErrInvalidSuggestionID     = errors.New("suggestion ID is required")
	ErrTenantContextRequired   = errors.New("workspace ID is required for tenant-isolated suggestion repository")
	ErrSuggestionDBUnavailable = errors.New("suggestion embedding database pool unavailable")
)

type suggestionTenantCtxKey struct{}

// WithTenantContext binds a workspace UUID onto ctx for tenant-isolated repository lookups and deletes.
func WithTenantContext(ctx context.Context, workspaceID uuid.UUID) context.Context {
	if workspaceID == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, suggestionTenantCtxKey{}, workspaceID)
}

func tenantFromContext(ctx context.Context) uuid.UUID {
	if ctx == nil {
		return uuid.Nil
	}
	if wsID, ok := ctx.Value(suggestionTenantCtxKey{}).(uuid.UUID); ok {
		return wsID
	}
	return uuid.Nil
}

// TenantTxRunner abstracts tenant-scoped PostgreSQL transactions (satisfied directly by *database.Client).
type TenantTxRunner interface {
	ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) error
}

func isNilTenantRunner(runner TenantTxRunner) bool {
	if runner == nil {
		return true
	}
	v := reflect.ValueOf(runner)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

// InMemorySuggestionEmbeddedRepository is an explicit in-memory repository for unit tests and offline pipelines.
type InMemorySuggestionEmbeddedRepository struct {
	mu             sync.RWMutex
	byUUID         map[string]*suggestionembedded.SuggestionEmbeddedEntity
	bySuggestionID map[string]string
}

// NewInMemorySuggestionEmbeddedRepository creates an ephemeral in-memory suggestion embedding repository.
func NewInMemorySuggestionEmbeddedRepository() *InMemorySuggestionEmbeddedRepository {
	return &InMemorySuggestionEmbeddedRepository{
		byUUID:         make(map[string]*suggestionembedded.SuggestionEmbeddedEntity),
		bySuggestionID: make(map[string]string),
	}
}

// SuggestionEmbeddedDatabaseRepository implements ISuggestionEmbeddedRepository backed by PostgreSQL
// drixy_embedding_vectors (via ExecWithTenant) when a database runner is configured, or an explicit
// in-memory backend when constructed without a database runner for unit tests.
type SuggestionEmbeddedDatabaseRepository struct {
	dbRunner     TenantTxRunner
	requireDB    bool
	mem          *InMemorySuggestionEmbeddedRepository
}

// NewSuggestionEmbeddedDatabaseRepository creates an in-memory-default repository instance unless
// WithDatabase attaches a PostgreSQL tenant runner.
func NewSuggestionEmbeddedDatabaseRepository() *SuggestionEmbeddedDatabaseRepository {
	return &SuggestionEmbeddedDatabaseRepository{
		mem: NewInMemorySuggestionEmbeddedRepository(),
	}
}

// NewPostgresSuggestionEmbeddedRepository creates a strictly PostgreSQL-backed suggestion embedding
// repository using drixy_embedding_vectors under ExecWithTenant RLS isolation. Calls fail closed if
// runner is nil.
func NewPostgresSuggestionEmbeddedRepository(runner TenantTxRunner) *SuggestionEmbeddedDatabaseRepository {
	repo := &SuggestionEmbeddedDatabaseRepository{
		requireDB: true,
	}
	if !isNilTenantRunner(runner) {
		repo.dbRunner = runner
	}
	return repo
}

// WithDatabase attaches a PostgreSQL tenant transaction runner (e.g., *database.Client) and disables
// in-memory fallback so all operations execute fail-closed against drixy_embedding_vectors.
func (r *SuggestionEmbeddedDatabaseRepository) WithDatabase(runner TenantTxRunner) *SuggestionEmbeddedDatabaseRepository {
	if r == nil {
		return nil
	}
	r.requireDB = true
	if !isNilTenantRunner(runner) {
		r.dbRunner = runner
	} else {
		r.dbRunner = nil
	}
	return r
}

func (r *SuggestionEmbeddedDatabaseRepository) activeRunner() (TenantTxRunner, bool, error) {
	if r == nil {
		return nil, true, ErrSuggestionDBUnavailable
	}
	if r.requireDB {
		if isNilTenantRunner(r.dbRunner) {
			return nil, true, ErrSuggestionDBUnavailable
		}
		return r.dbRunner, true, nil
	}
	if !isNilTenantRunner(r.dbRunner) {
		return r.dbRunner, true, nil
	}
	return nil, false, nil
}

func resolveSuggestionWorkspaceID(ctx context.Context, org *suggestionembedded.OrganizationRef, filterOrgID string) (uuid.UUID, error) {
	if org != nil && strings.TrimSpace(org.UUID) != "" {
		wsID, err := uuid.Parse(strings.TrimSpace(org.UUID))
		if err != nil || wsID == uuid.Nil {
			return uuid.Nil, fmt.Errorf("%w: invalid organization UUID %q", ErrTenantContextRequired, org.UUID)
		}
		return wsID, nil
	}
	if strings.TrimSpace(filterOrgID) != "" {
		wsID, err := uuid.Parse(strings.TrimSpace(filterOrgID))
		if err != nil || wsID == uuid.Nil {
			return uuid.Nil, fmt.Errorf("%w: invalid filter organization UUID %q", ErrTenantContextRequired, filterOrgID)
		}
		return wsID, nil
	}
	if ctxWsID := tenantFromContext(ctx); ctxWsID != uuid.Nil {
		return ctxWsID, nil
	}
	return uuid.Nil, ErrTenantContextRequired
}

func hashSuggestionContentKey(suggestionID string) string {
	sum := sha256.Sum256([]byte("suggestion:" + strings.TrimSpace(suggestionID)))
	return hex.EncodeToString(sum[:])
}

func formatSuggestionPGVector(vec []float64) any {
	if len(vec) != pgVectorDimension {
		return nil
	}
	var sb strings.Builder
	sb.WriteByte('[')
	for i, val := range vec {
		if i > 0 {
			sb.WriteByte(',')
		}
		if math.IsNaN(val) || math.IsInf(val, 0) {
			val = 0
		}
		sb.WriteString(strconv.FormatFloat(val, 'g', -1, 64))
	}
	sb.WriteByte(']')
	return sb.String()
}

func normalizeSuggestionForPersist(entity suggestionembedded.SuggestionEmbedded, wsID uuid.UUID) (suggestionembedded.SuggestionEmbedded, uuid.UUID, string, error) {
	rowID := uuid.New()
	if strings.TrimSpace(entity.UUID) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(entity.UUID))
		if err == nil && parsed != uuid.Nil {
			rowID = parsed
		}
	}
	entity.UUID = rowID.String()
	if entity.Organization == nil || strings.TrimSpace(entity.Organization.UUID) == "" {
		entity.Organization = &suggestionembedded.OrganizationRef{UUID: wsID.String()}
	}
	rawJSON, err := json.Marshal(entity)
	if err != nil {
		return entity, uuid.Nil, "", fmt.Errorf("failed marshaling suggestion payload: %w", err)
	}
	return entity, rowID, string(rawJSON), nil
}

func upsertSuggestionTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, entity suggestionembedded.SuggestionEmbedded) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	norm, rowID, rawJSON, err := normalizeSuggestionForPersist(entity, wsID)
	if err != nil {
		return nil, err
	}
	contentHash := hashSuggestionContentKey(norm.SuggestionID)
	dim := len(norm.SuggestionEmbed)
	if dim == 0 {
		dim = pgVectorDimension
	}
	vecArg := formatSuggestionPGVector(norm.SuggestionEmbed)

	tag, err := tx.Exec(ctx, `
		UPDATE drixy_embedding_vectors
		SET embedding_dim = $3,
		    raw_content = $4,
		    embedding = $5::vector,
		    updated_at = NOW()
		WHERE workspace_id = $1
		  AND entity_type = $2
		  AND content_hash = $6
	`, wsID, suggestionEntityType, dim, rawJSON, vecArg, contentHash)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		_, err = tx.Exec(ctx, `
			INSERT INTO drixy_embedding_vectors (
				id, workspace_id, entity_type, embedding_model, embedding_dim,
				content_hash, raw_content, embedding, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8::vector, NOW(), NOW()
			)
		`, rowID, wsID, suggestionEntityType, suggestionEmbeddingModel, dim, contentHash, rawJSON, vecArg)
		if err != nil {
			return nil, err
		}
	} else {
		var existingID string
		if scanErr := tx.QueryRow(ctx, `
			SELECT id::text
			FROM drixy_embedding_vectors
			WHERE workspace_id = $1 AND entity_type = $2 AND content_hash = $3
			LIMIT 1
		`, wsID, suggestionEntityType, contentHash).Scan(&existingID); scanErr == nil && existingID != "" {
			norm.UUID = existingID
		}
	}
	return suggestionembedded.NewSuggestionEmbeddedEntity(norm), nil
}

// Create inserts a new suggestion embedded record.
func (r *SuggestionEmbeddedDatabaseRepository) Create(
	ctx context.Context,
	entity suggestionembedded.SuggestionEmbedded,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	if entity.SuggestionID == "" {
		return nil, ErrInvalidSuggestionID
	}

	runner, useDB, err := r.activeRunner()
	if err != nil {
		return nil, err
	}
	if useDB {
		wsID, wsErr := resolveSuggestionWorkspaceID(ctx, entity.Organization, "")
		if wsErr != nil {
			return nil, wsErr
		}
		var out *suggestionembedded.SuggestionEmbeddedEntity
		if txErr := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			var execErr error
			out, execErr = upsertSuggestionTx(ctx, tx, wsID, entity)
			return execErr
		}); txErr != nil {
			return nil, fmt.Errorf("failed creating suggestion embedding in postgres: %w", txErr)
		}
		return out, nil
	}

	return r.mem.Create(ctx, entity)
}

func (r *InMemorySuggestionEmbeddedRepository) Create(
	ctx context.Context,
	entity suggestionembedded.SuggestionEmbedded,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	if entity.SuggestionID == "" {
		return nil, ErrInvalidSuggestionID
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if entity.UUID == "" {
		entity.UUID = uuid.New().String()
	}

	domainEntity := suggestionembedded.NewSuggestionEmbeddedEntity(entity)
	r.byUUID[entity.UUID] = domainEntity
	r.bySuggestionID[entity.SuggestionID] = entity.UUID

	return domainEntity, nil
}

func matchesSuggestionFilter(entity *suggestionembedded.SuggestionEmbeddedEntity, filter suggestionembedded.SuggestionFilter) bool {
	if filter.OrganizationID != "" {
		org := entity.Organization()
		if org == nil || org.UUID != filter.OrganizationID {
			return false
		}
	}
	if filter.RepositoryID != "" && entity.RepositoryID() != filter.RepositoryID {
		return false
	}
	if filter.RepositoryFullName != "" && entity.RepositoryFullName() != filter.RepositoryFullName {
		return false
	}
	if filter.Language != "" && !strings.EqualFold(entity.Language(), filter.Language) {
		return false
	}
	if filter.FeedbackType != "" && entity.FeedbackType() != filter.FeedbackType {
		return false
	}
	return true
}

func applySuggestionPagination(results []*suggestionembedded.SuggestionEmbeddedEntity, filter suggestionembedded.SuggestionFilter) []*suggestionembedded.SuggestionEmbeddedEntity {
	if filter.Offset > 0 {
		if filter.Offset >= len(results) {
			return []*suggestionembedded.SuggestionEmbeddedEntity{}
		}
		results = results[filter.Offset:]
	}
	if filter.Limit > 0 && len(results) > filter.Limit {
		results = results[:filter.Limit]
	}
	return results
}

// Find retrieves suggestion entities matching the filter criteria.
func (r *SuggestionEmbeddedDatabaseRepository) Find(
	ctx context.Context,
	filter suggestionembedded.SuggestionFilter,
) ([]*suggestionembedded.SuggestionEmbeddedEntity, error) {
	runner, useDB, err := r.activeRunner()
	if err != nil {
		return nil, err
	}
	if useDB {
		wsID, wsErr := resolveSuggestionWorkspaceID(ctx, nil, filter.OrganizationID)
		if wsErr != nil {
			return nil, wsErr
		}
		limit := filter.Limit
		if limit <= 0 {
			limit = 100
		}
		if limit > 500 {
			limit = 500
		}
		offset := filter.Offset
		if offset < 0 {
			offset = 0
		}
		results := make([]*suggestionembedded.SuggestionEmbeddedEntity, 0, limit)
		if txErr := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			rows, qErr := tx.Query(ctx, `
				SELECT id::text, raw_content
				FROM drixy_embedding_vectors
				WHERE workspace_id = $1
				  AND entity_type = $2
				  AND ($3 = '' OR raw_content::jsonb ->> 'repository_id' = $3)
				  AND ($4 = '' OR raw_content::jsonb ->> 'repository_full_name' = $4)
				  AND ($5 = '' OR LOWER(COALESCE(raw_content::jsonb ->> 'language', '')) = LOWER($5))
				  AND ($6 = '' OR raw_content::jsonb ->> 'feedback_type' = $6)
				ORDER BY created_at DESC
				LIMIT $7 OFFSET $8
			`, wsID, suggestionEntityType, filter.RepositoryID, filter.RepositoryFullName, filter.Language, filter.FeedbackType, limit, offset)
			if qErr != nil {
				return qErr
			}
			defer rows.Close()

			for rows.Next() {
				var idStr, rawJSON string
				if scanErr := rows.Scan(&idStr, &rawJSON); scanErr != nil {
					return scanErr
				}
				var obj suggestionembedded.SuggestionEmbedded
				if unmarshalErr := json.Unmarshal([]byte(rawJSON), &obj); unmarshalErr != nil {
					return fmt.Errorf("failed decoding suggestion embedding row %s: %w", idStr, unmarshalErr)
				}
				if obj.UUID == "" {
					obj.UUID = idStr
				}
				results = append(results, suggestionembedded.NewSuggestionEmbeddedEntity(obj))
			}
			return rows.Err()
		}); txErr != nil {
			return nil, fmt.Errorf("failed querying suggestion embeddings from postgres: %w", txErr)
		}
		return results, nil
	}

	return r.mem.Find(ctx, filter)
}

func (r *InMemorySuggestionEmbeddedRepository) Find(
	ctx context.Context,
	filter suggestionembedded.SuggestionFilter,
) ([]*suggestionembedded.SuggestionEmbeddedEntity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var results []*suggestionembedded.SuggestionEmbeddedEntity
	for _, entity := range r.byUUID {
		if matchesSuggestionFilter(entity, filter) {
			results = append(results, entity)
		}
	}
	return applySuggestionPagination(results, filter), nil
}

// FindOne retrieves a suggestion by suggestion ID.
func (r *SuggestionEmbeddedDatabaseRepository) FindOne(
	ctx context.Context,
	suggestionID string,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	if strings.TrimSpace(suggestionID) == "" {
		return nil, ErrInvalidSuggestionID
	}
	runner, useDB, err := r.activeRunner()
	if err != nil {
		return nil, err
	}
	if useDB {
		wsID, wsErr := resolveSuggestionWorkspaceID(ctx, nil, "")
		if wsErr != nil {
			return nil, wsErr
		}
		var entity *suggestionembedded.SuggestionEmbeddedEntity
		if txErr := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			var idStr, rawJSON string
			qErr := tx.QueryRow(ctx, `
				SELECT id::text, raw_content
				FROM drixy_embedding_vectors
				WHERE workspace_id = $1
				  AND entity_type = $2
				  AND content_hash = $3
				LIMIT 1
			`, wsID, suggestionEntityType, hashSuggestionContentKey(suggestionID)).Scan(&idStr, &rawJSON)
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			if qErr != nil {
				return qErr
			}
			var obj suggestionembedded.SuggestionEmbedded
			if unmarshalErr := json.Unmarshal([]byte(rawJSON), &obj); unmarshalErr != nil {
				return unmarshalErr
			}
			if obj.UUID == "" {
				obj.UUID = idStr
			}
			entity = suggestionembedded.NewSuggestionEmbeddedEntity(obj)
			return nil
		}); txErr != nil {
			return nil, fmt.Errorf("failed fetching suggestion embedding %q: %w", suggestionID, txErr)
		}
		return entity, nil
	}

	return r.mem.FindOne(ctx, suggestionID)
}

func (r *InMemorySuggestionEmbeddedRepository) FindOne(
	ctx context.Context,
	suggestionID string,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	u, exists := r.bySuggestionID[suggestionID]
	if !exists {
		return nil, nil
	}
	entity, exists := r.byUUID[u]
	if !exists {
		return nil, nil
	}
	return entity, nil
}

// FindByID retrieves a suggestion by internal UUID.
func (r *SuggestionEmbeddedDatabaseRepository) FindByID(
	ctx context.Context,
	id string,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	runner, useDB, err := r.activeRunner()
	if err != nil {
		return nil, err
	}
	if useDB {
		wsID, wsErr := resolveSuggestionWorkspaceID(ctx, nil, "")
		if wsErr != nil {
			return nil, wsErr
		}
		rowID, parseErr := uuid.Parse(strings.TrimSpace(id))
		if parseErr != nil || rowID == uuid.Nil {
			return nil, nil
		}
		var entity *suggestionembedded.SuggestionEmbeddedEntity
		if txErr := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			var rawJSON string
			qErr := tx.QueryRow(ctx, `
				SELECT raw_content
				FROM drixy_embedding_vectors
				WHERE workspace_id = $1
				  AND id = $2
				  AND entity_type = $3
				LIMIT 1
			`, wsID, rowID, suggestionEntityType).Scan(&rawJSON)
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			if qErr != nil {
				return qErr
			}
			var obj suggestionembedded.SuggestionEmbedded
			if unmarshalErr := json.Unmarshal([]byte(rawJSON), &obj); unmarshalErr != nil {
				return unmarshalErr
			}
			if obj.UUID == "" {
				obj.UUID = rowID.String()
			}
			entity = suggestionembedded.NewSuggestionEmbeddedEntity(obj)
			return nil
		}); txErr != nil {
			return nil, fmt.Errorf("failed fetching suggestion embedding by ID %q: %w", id, txErr)
		}
		return entity, nil
	}

	return r.mem.FindByID(ctx, id)
}

func (r *InMemorySuggestionEmbeddedRepository) FindByID(
	ctx context.Context,
	id string,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entity, exists := r.byUUID[id]
	if !exists {
		return nil, nil
	}
	return entity, nil
}

func mergeSuggestionFields(existingObj, data suggestionembedded.SuggestionEmbedded) suggestionembedded.SuggestionEmbedded {
	if len(data.SuggestionEmbed) > 0 {
		existingObj.SuggestionEmbed = data.SuggestionEmbed
	}
	if data.PullRequestNumber > 0 {
		existingObj.PullRequestNumber = data.PullRequestNumber
	}
	if data.RepositoryID != "" {
		existingObj.RepositoryID = data.RepositoryID
	}
	if data.RepositoryFullName != "" {
		existingObj.RepositoryFullName = data.RepositoryFullName
	}
	if data.Organization != nil {
		existingObj.Organization = data.Organization
	}
	if data.Label != "" {
		existingObj.Label = data.Label
	}
	if data.Severity != "" {
		existingObj.Severity = data.Severity
	}
	if data.FeedbackType != "" {
		existingObj.FeedbackType = data.FeedbackType
	}
	if data.ImprovedCode != "" {
		existingObj.ImprovedCode = data.ImprovedCode
	}
	if data.SuggestionContent != "" {
		existingObj.SuggestionContent = data.SuggestionContent
	}
	if data.OneSentenceSummary != "" {
		existingObj.OneSentenceSummary = data.OneSentenceSummary
	}
	if data.Language != "" {
		existingObj.Language = data.Language
	}
	return existingObj
}

// Update modifies an existing suggestion embedding record.
func (r *SuggestionEmbeddedDatabaseRepository) Update(
	ctx context.Context,
	suggestionID string,
	data suggestionembedded.SuggestionEmbedded,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	if suggestionID == "" {
		return nil, ErrInvalidSuggestionID
	}

	runner, useDB, err := r.activeRunner()
	if err != nil {
		return nil, err
	}
	if useDB {
		wsID, wsErr := resolveSuggestionWorkspaceID(ctx, data.Organization, "")
		if wsErr != nil {
			return nil, wsErr
		}
		var updatedEntity *suggestionembedded.SuggestionEmbeddedEntity
		if txErr := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			var idStr, rawJSON string
			contentHash := hashSuggestionContentKey(suggestionID)
			qErr := tx.QueryRow(ctx, `
				SELECT id::text, raw_content
				FROM drixy_embedding_vectors
				WHERE workspace_id = $1
				  AND entity_type = $2
				  AND content_hash = $3
				LIMIT 1
			`, wsID, suggestionEntityType, contentHash).Scan(&idStr, &rawJSON)
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrSuggestionNotFound
			}
			if qErr != nil {
				return qErr
			}
			var existingObj suggestionembedded.SuggestionEmbedded
			if unmarshalErr := json.Unmarshal([]byte(rawJSON), &existingObj); unmarshalErr != nil {
				return unmarshalErr
			}
			merged := mergeSuggestionFields(existingObj, data)
			merged.UUID = idStr
			newJSON, marshalErr := json.Marshal(merged)
			if marshalErr != nil {
				return marshalErr
			}
			dim := len(merged.SuggestionEmbed)
			if dim == 0 {
				dim = pgVectorDimension
			}
			vecArg := formatSuggestionPGVector(merged.SuggestionEmbed)
			if _, execErr := tx.Exec(ctx, `
				UPDATE drixy_embedding_vectors
				SET embedding_dim = $3,
				    raw_content = $4,
				    embedding = COALESCE($5::vector, embedding),
				    updated_at = NOW()
				WHERE workspace_id = $1
				  AND entity_type = $2
				  AND content_hash = $6
			`, wsID, suggestionEntityType, dim, string(newJSON), vecArg, contentHash); execErr != nil {
				return execErr
			}
			updatedEntity = suggestionembedded.NewSuggestionEmbeddedEntity(merged)
			return nil
		}); txErr != nil {
			if errors.Is(txErr, ErrSuggestionNotFound) {
				return nil, ErrSuggestionNotFound
			}
			return nil, fmt.Errorf("failed updating suggestion embedding %q: %w", suggestionID, txErr)
		}
		return updatedEntity, nil
	}

	return r.mem.Update(ctx, suggestionID, data)
}

func (r *InMemorySuggestionEmbeddedRepository) Update(
	ctx context.Context,
	suggestionID string,
	data suggestionembedded.SuggestionEmbedded,
) (*suggestionembedded.SuggestionEmbeddedEntity, error) {
	if suggestionID == "" {
		return nil, ErrInvalidSuggestionID
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	u, exists := r.bySuggestionID[suggestionID]
	if !exists {
		return nil, ErrSuggestionNotFound
	}

	existing := r.byUUID[u]
	updated := suggestionembedded.NewSuggestionEmbeddedEntity(mergeSuggestionFields(existing.ToObject(), data))
	r.byUUID[u] = updated
	return updated, nil
}

// Delete removes an embedded suggestion record by suggestion ID.
func (r *SuggestionEmbeddedDatabaseRepository) Delete(ctx context.Context, suggestionID string) error {
	if strings.TrimSpace(suggestionID) == "" {
		return ErrInvalidSuggestionID
	}
	runner, useDB, err := r.activeRunner()
	if err != nil {
		return err
	}
	if useDB {
		wsID, wsErr := resolveSuggestionWorkspaceID(ctx, nil, "")
		if wsErr != nil {
			return wsErr
		}
		if txErr := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			tag, execErr := tx.Exec(ctx, `
				DELETE FROM drixy_embedding_vectors
				WHERE workspace_id = $1
				  AND entity_type = $2
				  AND content_hash = $3
			`, wsID, suggestionEntityType, hashSuggestionContentKey(suggestionID))
			if execErr != nil {
				return execErr
			}
			if tag.RowsAffected() == 0 {
				return ErrSuggestionNotFound
			}
			return nil
		}); txErr != nil {
			if errors.Is(txErr, ErrSuggestionNotFound) {
				return ErrSuggestionNotFound
			}
			return fmt.Errorf("failed deleting suggestion embedding %q: %w", suggestionID, txErr)
		}
		return nil
	}

	return r.mem.Delete(ctx, suggestionID)
}

func (r *InMemorySuggestionEmbeddedRepository) Delete(ctx context.Context, suggestionID string) error {
	if strings.TrimSpace(suggestionID) == "" {
		return ErrInvalidSuggestionID
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	u, exists := r.bySuggestionID[suggestionID]
	if !exists {
		return ErrSuggestionNotFound
	}
	delete(r.bySuggestionID, suggestionID)
	delete(r.byUUID, u)
	return nil
}

// BulkInsert inserts multiple suggestion embeddings.
func (r *SuggestionEmbeddedDatabaseRepository) BulkInsert(
	ctx context.Context,
	entities []suggestionembedded.SuggestionEmbedded,
) ([]*suggestionembedded.SuggestionEmbeddedEntity, error) {
	if len(entities) == 0 {
		return []*suggestionembedded.SuggestionEmbeddedEntity{}, nil
	}

	runner, useDB, err := r.activeRunner()
	if err != nil {
		return nil, err
	}
	if useDB {
		byWorkspace := make(map[uuid.UUID][]int)
		for idx, e := range entities {
			if strings.TrimSpace(e.SuggestionID) == "" {
				return nil, ErrInvalidSuggestionID
			}
			wsID, wsErr := resolveSuggestionWorkspaceID(ctx, e.Organization, "")
			if wsErr != nil {
				return nil, wsErr
			}
			byWorkspace[wsID] = append(byWorkspace[wsID], idx)
		}
		out := make([]*suggestionembedded.SuggestionEmbeddedEntity, len(entities))
		for wsID, indices := range byWorkspace {
			if txErr := runner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
				for _, idx := range indices {
					persisted, execErr := upsertSuggestionTx(ctx, tx, wsID, entities[idx])
					if execErr != nil {
						return execErr
					}
					out[idx] = persisted
				}
				return nil
			}); txErr != nil {
				return nil, fmt.Errorf("failed bulk inserting suggestion embeddings into postgres: %w", txErr)
			}
		}
		return out, nil
	}

	return r.mem.BulkInsert(ctx, entities)
}

func (r *InMemorySuggestionEmbeddedRepository) BulkInsert(
	ctx context.Context,
	entities []suggestionembedded.SuggestionEmbedded,
) ([]*suggestionembedded.SuggestionEmbeddedEntity, error) {
	if len(entities) == 0 {
		return []*suggestionembedded.SuggestionEmbeddedEntity{}, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	created := make([]*suggestionembedded.SuggestionEmbeddedEntity, 0, len(entities))
	for _, e := range entities {
		if e.UUID == "" {
			e.UUID = uuid.New().String()
		}
		domainEntity := suggestionembedded.NewSuggestionEmbeddedEntity(e)
		r.byUUID[e.UUID] = domainEntity
		if e.SuggestionID != "" {
			r.bySuggestionID[e.SuggestionID] = e.UUID
		}
		created = append(created, domainEntity)
	}

	return created, nil
}
