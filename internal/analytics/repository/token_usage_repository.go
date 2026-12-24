package repository

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/analytics/usage"
	"github.com/scandrix/backend/internal/core/log"
	"github.com/scandrix/backend/internal/database"
)

type tokenTenantTxRunner interface {
	ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(tx pgx.Tx) error) error
}

// RawSpanRecord represents an ingested AI token telemetry span stored in the analytics database.
type RawSpanRecord struct {
	CorrelationID  string             `json:"correlationId"`
	OrganizationID string             `json:"organizationId"`
	RepositoryID   string             `json:"repositoryId,omitempty"`
	Developer      string             `json:"developer,omitempty"`
	PRNumber       int                `json:"prNumber"`
	Timestamp      time.Time          `json:"timestamp"`
	Duration       int64              `json:"duration"`
	TokenUsage     log.TokenUsageTu   `json:"tokenUsage"`
}

// TokenUsageRepository provides memory-backed (unit tests) and PostgreSQL-backed persistence for token analytics.
type TokenUsageRepository struct {
	mu           sync.RWMutex
	records      []RawSpanRecord
	resolver     *pricing.PricingResolver
	dbClient     *database.Client
	tenantRunner tokenTenantTxRunner
}

// WithDatabase attaches a PostgreSQL tenant-aware client so usage writes and queries persist to token_usage_records.
func (r *TokenUsageRepository) WithDatabase(client *database.Client) *TokenUsageRepository {
	if r != nil {
		r.dbClient = client
		if client != nil && client.Pool != nil {
			r.tenantRunner = client
		} else {
			r.tenantRunner = nil
		}
	}
	return r
}

func (r *TokenUsageRepository) withTenantRunner(runner tokenTenantTxRunner) *TokenUsageRepository {
	if r != nil {
		r.tenantRunner = runner
	}
	return r
}

// NewTokenUsageRepository creates a new token usage repository.
func NewTokenUsageRepository(resolver *pricing.PricingResolver) *TokenUsageRepository {
	return &TokenUsageRepository{
		records:  make([]RawSpanRecord, 0),
		resolver: resolver,
	}
}

func (r *TokenUsageRepository) computeSpanCostUSD(ctx context.Context, span RawSpanRecord) (float64, bool) {
	if r.resolver == nil || strings.TrimSpace(span.TokenUsage.Model) == "" {
		return 0, false
	}
	calc := pricing.NewModelCostCalculator(r.resolver)
	total, err := calc.TotalCost(ctx, []pricing.CostUsageRow{
		{
			Model:           span.TokenUsage.Model,
			Input:           span.TokenUsage.Input,
			Output:          span.TokenUsage.Output,
			OutputReasoning: span.TokenUsage.Reasoning,
			CacheRead:       span.TokenUsage.CacheRead,
			CacheWrite:      span.TokenUsage.CacheWrite,
		},
	}, nil)
	if err != nil || total < 0 {
		return 0, false
	}
	return total, true
}

func deterministicSpanID(wsID uuid.UUID, span RawSpanRecord, model, area string) uuid.UUID {
	corr := strings.TrimSpace(span.CorrelationID)
	if corr == "" {
		return uuid.New()
	}
	key := fmt.Sprintf("token_usage:%s:%s:%s:%s:%d:%d:%t:%s",
		wsID.String(), corr, model, area,
		span.TokenUsage.Input, span.TokenUsage.Output, span.TokenUsage.IsByok,
		span.Timestamp.UTC().Format(time.RFC3339Nano),
	)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key))
}

// IngestSpan records a raw token usage telemetry span, persisting into PostgreSQL when backed by a database client.
func (r *TokenUsageRepository) IngestSpan(ctx context.Context, span RawSpanRecord) error {
	if r == nil {
		return errors.New("token usage repository is nil")
	}
	if span.Timestamp.IsZero() {
		span.Timestamp = time.Now().UTC()
	} else {
		span.Timestamp = span.Timestamp.UTC()
	}
	if span.TokenUsage.Total == 0 && (span.TokenUsage.Input > 0 || span.TokenUsage.Output > 0) {
		span.TokenUsage.Total = span.TokenUsage.Input + span.TokenUsage.Output
	}

	if r.tenantRunner != nil {
		wsID, err := uuid.Parse(strings.TrimSpace(span.OrganizationID))
		if err != nil || wsID == uuid.Nil {
			return fmt.Errorf("token usage ingest requires valid workspace UUID organization_id %q", span.OrganizationID)
		}

		var reviewIDPtr *uuid.UUID
		if corrID, parseErr := uuid.Parse(strings.TrimSpace(span.CorrelationID)); parseErr == nil && corrID != uuid.Nil {
			reviewIDPtr = &corrID
		}
		model := strings.TrimSpace(span.TokenUsage.Model)
		area := strings.TrimSpace(string(span.TokenUsage.Area))
		if area == "" {
			area = string(log.AreaReview)
		}
		costUSD, priced := r.computeSpanCostUSD(ctx, span)
		if !priced && (span.TokenUsage.Input > 0 || span.TokenUsage.Output > 0) {
			slog.Warn("token usage pricing lookup unavailable; persisting 0.0 into NOT NULL cost_usd column",
				"workspace_id", wsID, "model", model, "area", area)
		}
		spanID := deterministicSpanID(wsID, span, model, area)

		persistErr := r.tenantRunner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
			_, execErr := tx.Exec(ctx, `
				WITH resolved_review AS (
					SELECT id FROM pull_request_reviews
					WHERE id = $3 AND workspace_id = $2
					LIMIT 1
				)
				INSERT INTO token_usage_records (
					id, workspace_id, review_id, model, area,
					prompt_tokens, completion_tokens, cost_usd, is_byok, created_at
				) VALUES (
					$1, $2, (SELECT id FROM resolved_review), $4, $5,
					$6, $7, $8, $9, $10
				)
				ON CONFLICT (id) DO NOTHING
			`,
				spanID,
				wsID,
				reviewIDPtr,
				model,
				area,
				span.TokenUsage.Input,
				span.TokenUsage.Output,
				costUSD,
				span.TokenUsage.IsByok,
				span.Timestamp,
			)
			return execErr
		})
		if persistErr != nil {
			return fmt.Errorf("failed persisting token_usage_records span: %w", persistErr)
		}
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, span)
	return nil
}

func matchesSpanQuery(rec RawSpanRecord, q usage.TokenUsageQueryContract) bool {
	if q.OrganizationID != "" && rec.OrganizationID != q.OrganizationID {
		return false
	}
	if !q.Start.IsZero() && rec.Timestamp.Before(q.Start) {
		return false
	}
	if !q.End.IsZero() && rec.Timestamp.After(q.End) {
		return false
	}
	if q.BYOK && !rec.TokenUsage.IsByok {
		return false
	}
	if !q.BYOK && rec.TokenUsage.IsByok {
		return false
	}
	if q.RepositoryID != "" && !strings.EqualFold(strings.TrimSpace(rec.RepositoryID), strings.TrimSpace(q.RepositoryID)) {
		return false
	}
	if q.Developer != "" && !strings.EqualFold(strings.TrimSpace(rec.Developer), strings.TrimSpace(q.Developer)) {
		return false
	}
	if q.PRNumber != nil && rec.PRNumber != *q.PRNumber {
		return false
	}
	if len(q.PRNumbers) > 0 {
		found := false
		for _, p := range q.PRNumbers {
			if p == rec.PRNumber {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if q.Models != "" {
		recModel := strings.ToLower(strings.TrimSpace(rec.TokenUsage.Model))
		parts := strings.Split(q.Models, ",")
		matchedModel := false
		for _, part := range parts {
			token := strings.ToLower(strings.TrimSpace(part))
			if token == "" {
				continue
			}
			if strings.Contains(recModel, token) {
				matchedModel = true
				break
			}
		}
		if !matchedModel {
			return false
		}
	}
	return true
}

// FilterSpans returns in-memory spans matching the query criteria.
func (r *TokenUsageRepository) filterSpans(q usage.TokenUsageQueryContract) []RawSpanRecord {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var matched []RawSpanRecord
	for _, rec := range r.records {
		if matchesSpanQuery(rec, q) {
			matched = append(matched, rec)
		}
	}

	return matched
}

func (r *TokenUsageRepository) filterSpansWithContext(ctx context.Context, q usage.TokenUsageQueryContract) ([]RawSpanRecord, error) {
	if r.tenantRunner == nil {
		return r.filterSpans(q), nil
	}

	wsID, err := uuid.Parse(strings.TrimSpace(q.OrganizationID))
	if err != nil || wsID == uuid.Nil {
		return nil, fmt.Errorf("token usage query requires valid workspace UUID organization_id %q", q.OrganizationID)
	}

	var startPtr, endPtr *time.Time
	if !q.Start.IsZero() {
		t := q.Start.UTC()
		startPtr = &t
	}
	if !q.End.IsZero() {
		t := q.End.UTC()
		endPtr = &t
	}

	dbRows := make([]RawSpanRecord, 0)
	queryErr := r.tenantRunner.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				t.id::text,
				COALESCE(t.review_id::text, ''),
				COALESCE(t.model, ''),
				COALESCE(t.area, 'review'),
				t.prompt_tokens,
				t.completion_tokens,
				t.is_byok,
				t.created_at,
				COALESCE(pr.pull_number, 0),
				COALESCE(pr.repository_id::text, ''),
				COALESCE(pr.author_username, '')
			FROM token_usage_records t
			LEFT JOIN pull_request_reviews pr
			  ON pr.id = t.review_id AND pr.workspace_id = t.workspace_id
			WHERE t.workspace_id = $1
			  AND t.is_byok = $2
			  AND ($3::timestamptz IS NULL OR t.created_at >= $3)
			  AND ($4::timestamptz IS NULL OR t.created_at <= $4)
			ORDER BY t.created_at ASC
		`, wsID, q.BYOK, startPtr, endPtr)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var idStr, reviewIDStr, modelName, areaStr, repoIDStr, author string
			var promptTok, completionTok int64
			var isByok bool
			var createdAt time.Time
			var prNum int
			if scanErr := rows.Scan(
				&idStr, &reviewIDStr, &modelName, &areaStr,
				&promptTok, &completionTok, &isByok, &createdAt,
				&prNum, &repoIDStr, &author,
			); scanErr != nil {
				return scanErr
			}

			corrID := reviewIDStr
			if corrID == "" {
				corrID = "db:" + idStr
			}
			area := log.TokenUsageArea(areaStr)
			rec := RawSpanRecord{
				CorrelationID:  corrID,
				OrganizationID: wsID.String(),
				RepositoryID:   repoIDStr,
				Developer:      author,
				PRNumber:       prNum,
				Timestamp:      createdAt.UTC(),
				TokenUsage: log.TokenUsageTu{
					IsByok: isByok,
					Model:  modelName,
					Input:  promptTok,
					Output: completionTok,
					Total:  promptTok + completionTok,
					Area:   area,
					Route:  log.RouteFromArea(area),
				},
			}
			if matchesSpanQuery(rec, q) {
				dbRows = append(dbRows, rec)
			}
		}
		return rows.Err()
	})
	if queryErr != nil {
		return nil, fmt.Errorf("failed querying token_usage_records: %w", queryErr)
	}

	return dbRows, nil
}

// GetSummary returns flat totals across all matching spans.
func (r *TokenUsageRepository) GetSummary(ctx context.Context, q usage.TokenUsageQueryContract) (usage.UsageSummaryContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return usage.UsageSummaryContract{}, err
	}
	return aggregateSummaryFromSpans(spans), nil
}

func aggregateSummaryFromSpans(spans []RawSpanRecord) usage.UsageSummaryContract {
	var summary usage.UsageSummaryContract
	for _, s := range spans {
		summary.Input += s.TokenUsage.Input
		summary.Output += s.TokenUsage.Output
		summary.Total += s.TokenUsage.Total
		summary.OutputReasoning += s.TokenUsage.Reasoning
		summary.CacheRead += s.TokenUsage.CacheRead
		summary.CacheWrite += s.TokenUsage.CacheWrite
	}
	return summary
}

// GetSummaryByModel aggregates token usage grouped by model name with optional tier breakdowns.
func (r *TokenUsageRepository) GetSummaryByModel(ctx context.Context, q usage.TokenUsageQueryContract) ([]usage.BaseUsageContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return r.aggregateSummaryByModelFromSpans(ctx, spans), nil
}

func (r *TokenUsageRepository) aggregateSummaryByModelFromSpans(ctx context.Context, spans []RawSpanRecord) []usage.BaseUsageContract {

	var thresholdsMap map[string][]int64
	if r.resolver != nil {
		thresholdsMap = r.resolver.TieredInputThresholds(ctx)
	}

	grouped := make(map[string]*usage.BaseUsageContract)

	for _, s := range spans {
		model := strings.TrimSpace(s.TokenUsage.Model)
		if model == "" {
			model = pricing.UnknownModel
		}

		entry, ok := grouped[model]
		if !ok {
			entry = &usage.BaseUsageContract{
				Model: model,
			}
			grouped[model] = entry
		}

		entry.Input += s.TokenUsage.Input
		entry.Output += s.TokenUsage.Output
		entry.Total += s.TokenUsage.Total
		entry.OutputReasoning += s.TokenUsage.Reasoning
		entry.CacheRead += s.TokenUsage.CacheRead
		entry.CacheWrite += s.TokenUsage.CacheWrite

		// Determine tier bracket if thresholds exist
		if thresholds, hasTiers := thresholdsMap[model]; hasTiers && len(thresholds) > 0 {
			bracket := 0
			for idx, th := range thresholds {
				if s.TokenUsage.Input > th {
					bracket = idx + 1
				}
			}

			for len(entry.ByTier) <= bracket {
				entry.ByTier = append(entry.ByTier, usage.TierUsage{})
			}
			entry.ByTier[bracket].Input += s.TokenUsage.Input
			entry.ByTier[bracket].Output += s.TokenUsage.Output
			entry.ByTier[bracket].Total += s.TokenUsage.Total
			entry.ByTier[bracket].OutputReasoning += s.TokenUsage.Reasoning
			entry.ByTier[bracket].CacheRead += s.TokenUsage.CacheRead
			entry.ByTier[bracket].CacheWrite += s.TokenUsage.CacheWrite
		}
	}

	result := make([]usage.BaseUsageContract, 0, len(grouped))
	for _, item := range grouped {
		result = append(result, *item)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Model < result[j].Model
	})

	return result
}

// GetDailyUsage returns usage grouped by date and model.
func (r *TokenUsageRepository) GetDailyUsage(ctx context.Context, q usage.TokenUsageQueryContract) ([]usage.DailyUsageResultContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return aggregateDailyUsageFromSpans(spans), nil
}

func aggregateDailyUsageFromSpans(spans []RawSpanRecord) []usage.DailyUsageResultContract {
	grouped := make(map[string]*usage.DailyUsageResultContract)

	for _, s := range spans {
		dateStr := s.Timestamp.Format("2006-01-02")
		model := strings.TrimSpace(s.TokenUsage.Model)
		key := fmt.Sprintf("%s|%s", dateStr, model)

		entry, ok := grouped[key]
		if !ok {
			entry = &usage.DailyUsageResultContract{
				BaseUsageContract: usage.BaseUsageContract{
					Model: model,
				},
				Date: dateStr,
			}
			grouped[key] = entry
		}

		entry.Input += s.TokenUsage.Input
		entry.Output += s.TokenUsage.Output
		entry.Total += s.TokenUsage.Total
		entry.OutputReasoning += s.TokenUsage.Reasoning
		entry.CacheRead += s.TokenUsage.CacheRead
		entry.CacheWrite += s.TokenUsage.CacheWrite
	}

	result := make([]usage.DailyUsageResultContract, 0, len(grouped))
	for _, item := range grouped {
		result = append(result, *item)
	}

	sort.Slice(result, func(i, j int) bool {
		if result[i].Date == result[j].Date {
			return result[i].Model < result[j].Model
		}
		return result[i].Date < result[j].Date
	})

	return result
}

// GetModelCredentialPairs returns distinct (model, credentialId) pairs recorded on BYOK usage.
func (r *TokenUsageRepository) GetModelCredentialPairs(ctx context.Context, q usage.TokenUsageQueryContract) ([]usage.ModelCredentialPair, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	pairs := make([]usage.ModelCredentialPair, 0)

	for _, s := range spans {
		model := strings.TrimSpace(s.TokenUsage.Model)
		cred := strings.TrimSpace(s.TokenUsage.CredentialID)
		if model != "" && cred != "" {
			key := fmt.Sprintf("%s|%s", model, cred)
			if !seen[key] {
				seen[key] = true
				pairs = append(pairs, usage.ModelCredentialPair{
					Model:        model,
					CredentialID: cred,
				})
			}
		}
	}

	return pairs, nil
}

// GetUsageByPr returns token usage grouped by pull request number and model.
func (r *TokenUsageRepository) GetUsageByPr(ctx context.Context, q usage.TokenUsageQueryContract) ([]usage.UsageByPrResultContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return aggregateUsageByPrFromSpans(spans), nil
}

func aggregateUsageByPrFromSpans(spans []RawSpanRecord) []usage.UsageByPrResultContract {
	grouped := make(map[string]*usage.UsageByPrResultContract)

	for _, s := range spans {
		model := strings.TrimSpace(s.TokenUsage.Model)
		key := fmt.Sprintf("%d|%s", s.PRNumber, model)

		entry, ok := grouped[key]
		if !ok {
			entry = &usage.UsageByPrResultContract{
				BaseUsageContract: usage.BaseUsageContract{
					Model: model,
				},
				PRNumber: s.PRNumber,
			}
			grouped[key] = entry
		}

		entry.Input += s.TokenUsage.Input
		entry.Output += s.TokenUsage.Output
		entry.Total += s.TokenUsage.Total
		entry.OutputReasoning += s.TokenUsage.Reasoning
		entry.CacheRead += s.TokenUsage.CacheRead
		entry.CacheWrite += s.TokenUsage.CacheWrite
	}

	result := make([]usage.UsageByPrResultContract, 0, len(grouped))
	for _, item := range grouped {
		result = append(result, *item)
	}

	sort.Slice(result, func(i, j int) bool {
		if result[i].PRNumber == result[j].PRNumber {
			return result[i].Model < result[j].Model
		}
		return result[i].PRNumber < result[j].PRNumber
	})

	return result
}

// GetDailyUsageByPr returns token usage grouped by date, pull request, and model.
func (r *TokenUsageRepository) GetDailyUsageByPr(ctx context.Context, q usage.TokenUsageQueryContract) ([]usage.DailyUsageByPrResultContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}
	grouped := make(map[string]*usage.DailyUsageByPrResultContract)

	for _, s := range spans {
		dateStr := s.Timestamp.Format("2006-01-02")
		model := strings.TrimSpace(s.TokenUsage.Model)
		key := fmt.Sprintf("%s|%d|%s", dateStr, s.PRNumber, model)

		entry, ok := grouped[key]
		if !ok {
			entry = &usage.DailyUsageByPrResultContract{
				UsageByPrResultContract: usage.UsageByPrResultContract{
					BaseUsageContract: usage.BaseUsageContract{
						Model: model,
					},
					PRNumber: s.PRNumber,
				},
				Date: dateStr,
			}
			grouped[key] = entry
		}

		entry.Input += s.TokenUsage.Input
		entry.Output += s.TokenUsage.Output
		entry.Total += s.TokenUsage.Total
		entry.OutputReasoning += s.TokenUsage.Reasoning
		entry.CacheRead += s.TokenUsage.CacheRead
		entry.CacheWrite += s.TokenUsage.CacheWrite
	}

	result := make([]usage.DailyUsageByPrResultContract, 0, len(grouped))
	for _, item := range grouped {
		result = append(result, *item)
	}

	sort.Slice(result, func(i, j int) bool {
		if result[i].Date == result[j].Date {
			return result[i].PRNumber < result[j].PRNumber
		}
		return result[i].Date < result[j].Date
	})

	return result, nil
}

// GetUsageByReview returns token usage grouped by correlation id (review run).
func (r *TokenUsageRepository) GetUsageByReview(ctx context.Context, q usage.TokenUsageQueryContract) ([]usage.UsageByReviewResultContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}
	grouped := make(map[string]*usage.UsageByReviewResultContract)

	for _, s := range spans {
		rev := strings.TrimSpace(s.CorrelationID)
		if rev == "" {
			rev = "unknown-review"
		}
		model := strings.TrimSpace(s.TokenUsage.Model)
		key := fmt.Sprintf("%s|%s", rev, model)

		entry, ok := grouped[key]
		if !ok {
			pr := s.PRNumber
			ts := s.Timestamp
			entry = &usage.UsageByReviewResultContract{
				BaseUsageContract: usage.BaseUsageContract{
					Model: model,
				},
				Review:    rev,
				PRNumber:  &pr,
				StartedAt: &ts,
			}
			grouped[key] = entry
		}

		entry.Input += s.TokenUsage.Input
		entry.Output += s.TokenUsage.Output
		entry.Total += s.TokenUsage.Total
		entry.OutputReasoning += s.TokenUsage.Reasoning
		entry.CacheRead += s.TokenUsage.CacheRead
		entry.CacheWrite += s.TokenUsage.CacheWrite
	}

	result := make([]usage.UsageByReviewResultContract, 0, len(grouped))
	for _, item := range grouped {
		result = append(result, *item)
	}
	return result, nil
}

// GetUsageByArea returns token usage grouped by process area.
func (r *TokenUsageRepository) GetUsageByArea(ctx context.Context, q usage.TokenUsageQueryContract) ([]usage.UsageByAreaResultContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return aggregateUsageByAreaFromSpans(spans), nil
}

func aggregateUsageByAreaFromSpans(spans []RawSpanRecord) []usage.UsageByAreaResultContract {
	grouped := make(map[string]*usage.UsageByAreaResultContract)

	for _, s := range spans {
		area := string(s.TokenUsage.Area)
		if area == "" {
			area = string(log.AreaOther)
		}
		model := strings.TrimSpace(s.TokenUsage.Model)
		key := fmt.Sprintf("%s|%s", area, model)

		entry, ok := grouped[key]
		if !ok {
			entry = &usage.UsageByAreaResultContract{
				BaseUsageContract: usage.BaseUsageContract{
					Model: model,
				},
				Area: area,
			}
			grouped[key] = entry
		}

		entry.Input += s.TokenUsage.Input
		entry.Output += s.TokenUsage.Output
		entry.Total += s.TokenUsage.Total
		entry.OutputReasoning += s.TokenUsage.Reasoning
		entry.CacheRead += s.TokenUsage.CacheRead
		entry.CacheWrite += s.TokenUsage.CacheWrite
	}

	result := make([]usage.UsageByAreaResultContract, 0, len(grouped))
	for _, item := range grouped {
		result = append(result, *item)
	}
	return result
}

// GetUsageOverview combines summary, byModel, daily, byPr, byArea, byTaskArea, and byTaskModelSpan.
func (r *TokenUsageRepository) GetUsageOverview(ctx context.Context, q usage.TokenUsageQueryContract) (*usage.UsageOverviewReportContract, error) {
	spans, err := r.filterSpansWithContext(ctx, q)
	if err != nil {
		return nil, err
	}

	summary := aggregateSummaryFromSpans(spans)
	byModel := r.aggregateSummaryByModelFromSpans(ctx, spans)
	daily := aggregateDailyUsageFromSpans(spans)
	byPr := aggregateUsageByPrFromSpans(spans)
	byArea := aggregateUsageByAreaFromSpans(spans)

	taskAreaMap := make(map[string]*usage.UsageByTaskAreaResultContract)
	taskSpanMap := make(map[string]*usage.UsageByTaskModelSpanContract)

	for _, s := range spans {
		area := string(s.TokenUsage.Area)
		if area == "" {
			area = string(log.AreaOther)
		}
		task := s.TokenUsage.Route
		if task == "" {
			task = log.RouteFromArea(s.TokenUsage.Area)
		}
		model := strings.TrimSpace(s.TokenUsage.Model)

		// Task x Area
		taKey := fmt.Sprintf("%s|%s|%s", task, area, model)
		taEntry, ok := taskAreaMap[taKey]
		if !ok {
			taEntry = &usage.UsageByTaskAreaResultContract{
				BaseUsageContract: usage.BaseUsageContract{
					Model: model,
				},
				Task: task,
				Area: area,
			}
			taskAreaMap[taKey] = taEntry
		}
		taEntry.Input += s.TokenUsage.Input
		taEntry.Output += s.TokenUsage.Output
		taEntry.Total += s.TokenUsage.Total
		taEntry.OutputReasoning += s.TokenUsage.Reasoning
		taEntry.CacheRead += s.TokenUsage.CacheRead
		taEntry.CacheWrite += s.TokenUsage.CacheWrite

		// Task x Model Span
		tsKey := fmt.Sprintf("%s|%s", task, model)
		tsEntry, ok := taskSpanMap[tsKey]
		isoTime := s.Timestamp.Format(time.RFC3339)
		if !ok {
			tsEntry = &usage.UsageByTaskModelSpanContract{
				Task:    task,
				Model:   model,
				FirstAt: isoTime,
				LastAt:  isoTime,
			}
			taskSpanMap[tsKey] = tsEntry
		} else {
			if isoTime < tsEntry.FirstAt {
				tsEntry.FirstAt = isoTime
			}
			if isoTime > tsEntry.LastAt {
				tsEntry.LastAt = isoTime
			}
		}
	}

	byTaskArea := make([]usage.UsageByTaskAreaResultContract, 0, len(taskAreaMap))
	for _, item := range taskAreaMap {
		byTaskArea = append(byTaskArea, *item)
	}

	byTaskModelSpan := make([]usage.UsageByTaskModelSpanContract, 0, len(taskSpanMap))
	for _, item := range taskSpanMap {
		byTaskModelSpan = append(byTaskModelSpan, *item)
	}

	byModelRows := make([]usage.EnrichedModelUsage, len(byModel))
	for i, m := range byModel {
		byModelRows[i] = usage.EnrichedModelUsage{
			BaseUsageContract: m,
		}
	}

	return &usage.UsageOverviewReportContract{
		Summary: usage.UsageSummaryReportContract{
			Totals:  summary,
			ByModel: byModelRows,
		},
		Daily:           daily,
		ByPr:            byPr,
		ByArea:          byArea,
		ByTaskArea:      byTaskArea,
		ByTaskModelSpan: byTaskModelSpan,
	}, nil
}
