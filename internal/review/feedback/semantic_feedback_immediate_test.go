package feedback_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/embedding"
	"github.com/scandrix/backend/internal/review/feedback"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubLearningPub struct {
	topics     []string
	candidates []feedback.LearningCandidate
}

func (p *stubLearningPub) PublishLearningCandidate(_ context.Context, topic string, c feedback.LearningCandidate) error {
	p.topics = append(p.topics, topic)
	p.candidates = append(p.candidates, c)
	return nil
}

func TestSemanticFeedbackService_ImmediateCandidatePromotionOnSecondDismissal(t *testing.T) {
	store := newMockSecurityMemoryStore()
	svc := feedback.NewSemanticFeedbackService(store, embedding.NewDeterministicSemanticEmbedder())
	defer svc.Close()

	pub := &stubLearningPub{}
	svc.SetEventPublisher(pub)

	wsID := uuid.New()
	ctx := context.Background()

	f1 := &models.CodeFinding{
		ID:            uuid.New(),
		Fingerprint:   "fp-nonce-1",
		Title:         "CUSTOM-IDEMPOTENCY-KEY",
		Category:      "security",
		Description:   "Internal health check route uses read-only GET.",
		SuggestedDiff: "if r.Method == http.MethodGet { return true }",
	}
	f2 := &models.CodeFinding{
		ID:            uuid.New(),
		Fingerprint:   "fp-nonce-2",
		Title:         "CUSTOM-IDEMPOTENCY-KEY",
		Category:      "security",
		Description:   "Internal health check route uses read-only GET.",
		SuggestedDiff: "if r.Method == http.MethodGet { return true }",
	}

	// First dismissal: persisted in vector store, threshold not yet met.
	c1, err := svc.RecordDismissalAndPromote(ctx, wsID, "repo-1", 10, f1, "FALSE_POSITIVE", "alice@acme.com")
	require.NoError(t, err)
	assert.Nil(t, c1)
	assert.Empty(t, pub.candidates)

	// Second similar dismissal: immediately promotes & emits learning.candidate.created.
	c2, err := svc.RecordDismissalAndPromote(ctx, wsID, "repo-1", 11, f2, "FALSE_POSITIVE", "bob@acme.com")
	require.NoError(t, err)
	require.NotNil(t, c2)
	assert.Equal(t, 2, c2.EvidenceCount)
	require.Len(t, pub.topics, 1)
	assert.Equal(t, feedback.LearningCandidateTopic, pub.topics[0])

	// Third repeat dismissal in same cluster is deduplicated (no spam event).
	f3 := *f2
	f3.ID = uuid.New()
	f3.Fingerprint = "fp-nonce-3"
	c3, err := svc.RecordDismissalAndPromote(ctx, wsID, "repo-1", 12, &f3, "FALSE_POSITIVE", "carol@acme.com")
	require.NoError(t, err)
	assert.Nil(t, c3)
	assert.Len(t, pub.topics, 1)
}
