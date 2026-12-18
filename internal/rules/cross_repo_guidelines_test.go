package rules

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

type stubAccessChecker struct {
	allowed map[string]bool
}

func (s *stubAccessChecker) CanUserReadRepo(ctx context.Context, userID, workspaceID uuid.UUID, repoSlug string) (bool, error) {
	return s.allowed[repoSlug], nil
}

type stubFetcher struct {
	files map[string]string
	calls int
}

func (s *stubFetcher) FetchGuidelineFile(ctx context.Context, repoSlug, filePath, ref string) (string, error) {
	s.calls++
	v, ok := s.files[repoSlug+":"+filePath]
	if !ok {
		return "", fmt.Errorf("missing %s:%s", repoSlug, filePath)
	}
	return v, nil
}

type memPrefStore struct {
	states map[string]CrossRepoGuidelineEntry
}

func (m *memPrefStore) SetSoftOptOut(ctx context.Context, wsID, actor uuid.UUID, repo, path string, optedOut bool) error {
	k := repo + ":" + path
	e := m.states[k]
	e.SourceRepo = repo
	e.FilePath = path
	e.SoftOptedOut = optedOut
	m.states[k] = e
	return nil
}

func (m *memPrefStore) HardEraseGuideline(ctx context.Context, wsID uuid.UUID, repo, path string) error {
	delete(m.states, repo+":"+path)
	return nil
}

func (m *memPrefStore) ListStates(ctx context.Context, wsID uuid.UUID) (map[string]CrossRepoGuidelineEntry, error) {
	return m.states, nil
}

func TestCrossRepoGuidelineService_AccessGlobsCapAndOptOutModes(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	userID := uuid.New()

	access := &stubAccessChecker{allowed: map[string]bool{
		"acme/standards": true,
		"acme/private":   false,
	}}
	fetcher := &stubFetcher{files: map[string]string{
		"acme/standards:go/sec.md": "---\napplyTo:\n  - \"**/*.go\"\n---\nUse parameterized queries only.",
		"acme/standards:py/sec.md": "---\napplyTo: \"**/*.py\"\n---\nAvoid pickle.loads.",
		"acme/private:secret.md":   "Should never load",
	}}
	store := &memPrefStore{states: make(map[string]CrossRepoGuidelineEntry)}
	svc := NewCrossRepoGuidelineService(access, fetcher, store)

	// 1. User reads allowed Go guideline, skips non-matching Py guideline, blocks unauthorized private repo
	entries, warnings, err := svc.ResolveForReview(
		ctx, wsID, userID,
		[]string{"acme/standards:go/sec.md", "acme/standards:py/sec.md", "acme/private:secret.md"},
		[]string{"internal/api/handler.go"},
	)
	if err != nil {
		t.Fatalf("ResolveForReview error: %v", err)
	}
	if len(entries) != 1 || entries[0].FilePath != "go/sec.md" {
		t.Fatalf("expected only go/sec.md, got %+v", entries)
	}
	if len(warnings) != 1 {
		t.Fatalf("expected access warning for acme/private, got %v", warnings)
	}

	// 2. Web UI soft opt-out disables injection while retaining the preference record
	if err := svc.ApplyRemoval(ctx, wsID, userID, "acme/standards", "go/sec.md", GuidelineSoftOptOut); err != nil {
		t.Fatal(err)
	}
	if !store.states["acme/standards:go/sec.md"].SoftOptedOut {
		t.Fatal("expected soft opt-out flag persisted for UI audit trail")
	}
	entriesAfterOptOut, _, _ := svc.ResolveForReview(ctx, wsID, userID, []string{"acme/standards:go/sec.md"}, []string{"a.go"})
	if len(entriesAfterOptOut) != 0 {
		t.Fatalf("expected soft-opted-out guideline to be skipped, got %+v", entriesAfterOptOut)
	}

	// 3. `.scandrix.yaml` hard erasure purges the record cleanly
	if err := svc.ApplyRemoval(ctx, wsID, userID, "acme/standards", "go/sec.md", GuidelineHardErase); err != nil {
		t.Fatal(err)
	}
	if _, exists := store.states["acme/standards:go/sec.md"]; exists {
		t.Fatal("expected hard erasure to delete stored guideline row")
	}
}
