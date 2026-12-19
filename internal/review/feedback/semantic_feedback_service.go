// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package feedback

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm/embedding"
	"github.com/scandrix/backend/pkg/models"
)

const (
	// DefaultSemanticDistanceThreshold defines the maximum cosine distance
	// to qualify as a semantic duplicate (0.20 distance <=> 80% cosine similarity).
	DefaultSemanticDistanceThreshold = 0.20
	// DefaultImmediateLearningMinEvidence defines how many semantically matching
	// dismissals trigger an immediate learning.candidate.created promotion.
	DefaultImmediateLearningMinEvidence = 2
	// LearningCandidateTopic is the canonical outbox event topic for immediate learning promotion.
	LearningCandidateTopic = "learning.candidate.created"
)

// LearningCandidate represents an actionable workspace rule candidate promoted immediately
// once repeated dismissal/feedback evidence crosses threshold.
type LearningCandidate struct {
	ID                 uuid.UUID `json:"id"`
	WorkspaceID        uuid.UUID `json:"workspaceId"`
	RepositoryID       string    `json:"repositoryId,omitempty"`
	PullNumber         int       `json:"pullNumber,omitempty"`
	Category           string    `json:"category"`
	Title              string    `json:"title"`
	RuleSuggestion     string    `json:"ruleSuggestion"`
	EvidenceCount      int       `json:"evidenceCount"`
	Similarity         float64   `json:"similarity"`
	SourceFingerprints []string  `json:"sourceFingerprints,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
}

// LearningEventPublisher emits immediate learning promotion events onto the durable outbox/event bus.
type LearningEventPublisher interface {
	PublishLearningCandidate(ctx context.Context, topic string, candidate LearningCandidate) error
}

// SecurityMemoryStore abstracts pgvector and fingerprint operations for security memory.
type SecurityMemoryStore interface {
	UpsertSecurityMemoryWithEmbedding(ctx context.Context, wsID uuid.UUID, mem *database.SecurityMemoryRecord, emb []float32) error
	SearchSimilarSecurityFindings(ctx context.Context, wsID uuid.UUID, emb []float32, category string, limit int, maxDistance float64) ([]database.SecurityMemoryRecord, error)
	GetSecurityMemoryByFingerprint(ctx context.Context, wsID uuid.UUID, fingerprint string) (*database.SecurityMemoryRecord, error)
}

// SemanticFeedbackService orchestrates vector learning from dismissed findings
// and evaluates incoming candidate findings for automated suppression.
type SemanticFeedbackService struct {
	store                SecurityMemoryStore
	embedder             embedding.Embedder
	distanceThreshold    float64
	minClusterEvidence   int
	publisher            LearningEventPublisher
	promotedClusterCache *limiter.BoundedCache
}

// NewSemanticFeedbackService constructs a feedback learning engine.
func NewSemanticFeedbackService(store SecurityMemoryStore, embedder embedding.Embedder) *SemanticFeedbackService {
	if embedder == nil {
		embedder = embedding.NewDeterministicSemanticEmbedder()
	}
	return &SemanticFeedbackService{
		store:              store,
		embedder:           embedder,
		distanceThreshold:  DefaultSemanticDistanceThreshold,
		minClusterEvidence: DefaultImmediateLearningMinEvidence,
		promotedClusterCache: limiter.NewBoundedCache(limiter.BoundedCacheConfig{
			MaxEntries: 4096,
		}),
	}
}

// SetEventPublisher wires an outbox/event publisher for immediate learning.candidate.created emission.
func (s *SemanticFeedbackService) SetEventPublisher(pub LearningEventPublisher) {
	s.publisher = pub
}

// SetMinClusterEvidence configures the minimum matching dismissal count to emit a learning candidate.
func (s *SemanticFeedbackService) SetMinClusterEvidence(minCount int) {
	if minCount > 0 {
		s.minClusterEvidence = minCount
	}
}

// Close releases internal bounded cache resources cleanly.
func (s *SemanticFeedbackService) Close() {
	if s != nil && s.promotedClusterCache != nil {
		s.promotedClusterCache.Stop()
	}
}

// SetDistanceThreshold sets custom cosine distance gate (e.g. 0.15 for tighter match, 0.25 for looser).
func (s *SemanticFeedbackService) SetDistanceThreshold(threshold float64) {
	if threshold > 0 && threshold < 1.0 {
		s.distanceThreshold = threshold
	}
}

// RecordDismissal vectorizes and persists a dismissed finding into security memory.
func (s *SemanticFeedbackService) RecordDismissal(
	ctx context.Context,
	wsID uuid.UUID,
	finding *models.CodeFinding,
	reason string,
	actorEmail string,
) error {
	if s.store == nil || finding == nil {
		return nil
	}

	if reason == "" {
		reason = "FALSE_POSITIVE"
	}

	codeSnippet := finding.SuggestedDiff
	if codeSnippet == "" {
		codeSnippet = finding.Remediation
	}

	// Prepare semantic text for vectorization
	textToEmbed := FormatFindingForEmbedding(finding.Title, finding.Category, codeSnippet, finding.Description)
	vec, err := s.embedder.EmbedText(ctx, textToEmbed)
	if err != nil {
		slog.Warn("Failed generating embedding for dismissed finding; falling back to zero vector", "error", err, "title", finding.Title)
		vec = nil
	}

	rec := &database.SecurityMemoryRecord{
		ID:                 uuid.New(),
		WorkspaceID:        wsID,
		FindingFingerprint: finding.Fingerprint,
		Category:           finding.Category,
		RuleID:             finding.Title,
		CodeSnippet:        codeSnippet,
		Justification:      finding.Description,
		DismissalReason:    reason,
		CreatedAt:          time.Now().UTC(),
	}

	if err := s.store.UpsertSecurityMemoryWithEmbedding(ctx, wsID, rec, vec); err != nil {
		return fmt.Errorf("failed persisting security memory for dismissed finding: %w", err)
	}

	slog.Info("Successfully learned dismissed finding into security memory",
		"workspace_id", wsID,
		"rule", finding.Title,
		"fingerprint", finding.Fingerprint,
		"reason", reason,
		"actor", actorEmail,
	)

	return nil
}

// RecordDismissalAndPromote records a dismissal and immediately evaluates cluster similarity to
// emit a `learning.candidate.created` event without waiting for the nightly rule-learning cron.
func (s *SemanticFeedbackService) RecordDismissalAndPromote(
	ctx context.Context,
	wsID uuid.UUID,
	repoID string,
	prNumber int,
	finding *models.CodeFinding,
	reason string,
	actorEmail string,
) (*LearningCandidate, error) {
	if err := s.RecordDismissal(ctx, wsID, finding, reason, actorEmail); err != nil {
		return nil, err
	}
	if s.store == nil || finding == nil {
		return nil, nil
	}
	codeSnippet := finding.SuggestedDiff
	if codeSnippet == "" {
		codeSnippet = finding.Remediation
	}
	textToEmbed := FormatFindingForEmbedding(finding.Title, finding.Category, codeSnippet, finding.Description)
	vec, err := s.embedder.EmbedText(ctx, textToEmbed)
	if err != nil || len(vec) == 0 {
		return nil, nil
	}

	matches, err := s.store.SearchSimilarSecurityFindings(ctx, wsID, vec, finding.Category, 10, s.distanceThreshold)
	if err != nil || len(matches) < s.minClusterEvidence {
		return nil, nil
	}

	clusterKey := fmt.Sprintf("%s:%s:%s", wsID.String(), strings.ToLower(strings.TrimSpace(finding.Category)), strings.ToLower(strings.TrimSpace(finding.Title)))
	if s.promotedClusterCache != nil {
		if _, already := s.promotedClusterCache.Get(ctx, clusterKey); already {
			return nil, nil
		}
	}

	fps := make([]string, 0, len(matches))
	bestSim := 0.0
	for _, m := range matches {
		if m.FindingFingerprint != "" {
			fps = append(fps, m.FindingFingerprint)
		}
		if m.SimilarityScore > bestSim {
			bestSim = m.SimilarityScore
		}
	}
	candidate := LearningCandidate{
		ID:                 uuid.New(),
		WorkspaceID:        wsID,
		RepositoryID:       strings.TrimSpace(repoID),
		PullNumber:         prNumber,
		Category:           finding.Category,
		Title:              finding.Title,
		RuleSuggestion:     fmt.Sprintf("Avoid flagging %s pattern when %s (reason: %s).", finding.Title, strings.TrimSpace(finding.Description), reason),
		EvidenceCount:      len(matches),
		Similarity:         bestSim,
		SourceFingerprints: fps,
		CreatedAt:          time.Now().UTC(),
	}
	if s.publisher != nil {
		if pubErr := s.publisher.PublishLearningCandidate(ctx, LearningCandidateTopic, candidate); pubErr != nil {
			return nil, fmt.Errorf("publish learning candidate: %w", pubErr)
		}
	}
	if s.promotedClusterCache != nil {
		s.promotedClusterCache.Set(ctx, clusterKey, true, 24*time.Hour)
	}
	return &candidate, nil
}

// SuppressionDecision captures the evaluation result of a candidate finding.
type SuppressionDecision struct {
	ShouldSuppress   bool                           `json:"should_suppress"`
	IsExactMatch     bool                           `json:"is_exact_match"`
	SimilarityScore  float64                        `json:"similarity_score"`
	CosineDistance   float64                        `json:"cosine_distance"`
	HistoricalMemory *database.SecurityMemoryRecord `json:"historical_memory,omitempty"`
	Reason           string                         `json:"reason,omitempty"`
}

// CheckSuppression evaluates a candidate finding against historical security memory.
func (s *SemanticFeedbackService) CheckSuppression(
	ctx context.Context,
	wsID uuid.UUID,
	finding *models.CodeFinding,
) SuppressionDecision {
	if s.store == nil || finding == nil {
		return SuppressionDecision{ShouldSuppress: false}
	}

	// 1. Tier 1: Instant Exact Cryptographic Fingerprint Check
	if finding.Fingerprint != "" {
		if exactMem, err := s.store.GetSecurityMemoryByFingerprint(ctx, wsID, finding.Fingerprint); err == nil && exactMem != nil {
			return SuppressionDecision{
				ShouldSuppress:   isDismissalSuppressable(exactMem.DismissalReason),
				IsExactMatch:     true,
				SimilarityScore:  1.0,
				CosineDistance:   0.0,
				HistoricalMemory: exactMem,
				Reason:           fmt.Sprintf("Exact fingerprint match with historical dismissal (%s)", exactMem.DismissalReason),
			}
		}
	}

	// 2. Tier 2: Semantic Vector Cosine Similarity Search
	codeSnippet := finding.SuggestedDiff
	if codeSnippet == "" {
		codeSnippet = finding.Remediation
	}

	textToEmbed := FormatFindingForEmbedding(finding.Title, finding.Category, codeSnippet, finding.Description)
	vec, err := s.embedder.EmbedText(ctx, textToEmbed)
	if err != nil || len(vec) == 0 {
		return SuppressionDecision{ShouldSuppress: false}
	}

	matches, err := s.store.SearchSimilarSecurityFindings(ctx, wsID, vec, finding.Category, 1, s.distanceThreshold)
	if err != nil || len(matches) == 0 {
		return SuppressionDecision{ShouldSuppress: false}
	}

	bestMatch := matches[0]
	if isDismissalSuppressable(bestMatch.DismissalReason) {
		similarity := bestMatch.SimilarityScore
		dist := 1.0 - similarity
		return SuppressionDecision{
			ShouldSuppress:   true,
			IsExactMatch:     false,
			SimilarityScore:  similarity,
			CosineDistance:   dist,
			HistoricalMemory: &bestMatch,
			Reason: fmt.Sprintf("Semantic vector similarity (%.1f%%) matches historical dismissal (%s)",
				similarity*100.0, bestMatch.DismissalReason),
		}
	}

	return SuppressionDecision{ShouldSuppress: false}
}

// FormatFindingForEmbedding structures finding context for high-precision semantic search.
func FormatFindingForEmbedding(rule, category, codeSnippet, description string) string {
	var sb strings.Builder
	if rule != "" {
		sb.WriteString("Rule: ")
		sb.WriteString(rule)
		sb.WriteString("\n")
	}
	if category != "" {
		sb.WriteString("Category: ")
		sb.WriteString(category)
		sb.WriteString("\n")
	}
	if description != "" {
		sb.WriteString("Description: ")
		sb.WriteString(description)
		sb.WriteString("\n")
	}
	if codeSnippet != "" {
		sb.WriteString("Code:\n")
		sb.WriteString(strings.TrimSpace(codeSnippet))
	}
	return sb.String()
}

func isDismissalSuppressable(reason string) bool {
	clean := strings.ToUpper(strings.TrimSpace(reason))
	clean = strings.ReplaceAll(clean, "'", "")
	clean = strings.ReplaceAll(clean, "-", "_")
	clean = strings.ReplaceAll(clean, " ", "_")
	return clean == "FALSE_POSITIVE" || clean == "WONT_FIX" || clean == "IRRELEVANT" || clean == "INTENDED_BEHAVIOR" || clean == "SUPPRESS"
}

const (
	// DefaultCategoryMinSamples is the minimum resolved/dismissed developer feedback
	// count before a noisy non-critical category is auto-suppressed from inline review.
	DefaultCategoryMinSamples = 5
	// DefaultCategoryDismissalRatioThreshold suppresses categories dismissed >= 80% of the time.
	DefaultCategoryDismissalRatioThreshold = 0.80
)

// CategoryTrustStats tracks developer action rates per finding category.
type CategoryTrustStats struct {
	Dismissed int
	Addressed int
}

// DismissalRate returns dismissed / (dismissed + addressed), or 0 when no samples exist.
func (c CategoryTrustStats) DismissalRate() float64 {
	total := c.Dismissed + c.Addressed
	if total <= 0 {
		return 0
	}
	return float64(c.Dismissed) / float64(total)
}

// ShouldSuppressNoisyCategory auto-suppresses low-trust non-critical categories once
// developers repeatedly dismiss them (>= minSamples and >= ratioThreshold).
// CRITICAL and HIGH findings are never blanket-suppressed by category statistics.
func ShouldSuppressNoisyCategory(severity models.FindingSeverity, stats CategoryTrustStats) bool {
	if severity == models.SeverityCritical || severity == models.SeverityHigh {
		return false
	}
	total := stats.Dismissed + stats.Addressed
	if total < DefaultCategoryMinSamples {
		return false
	}
	return stats.DismissalRate() >= DefaultCategoryDismissalRatioThreshold
}
