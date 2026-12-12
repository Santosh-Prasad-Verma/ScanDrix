package consumer

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

func TestReviewTaskPayloadUnmarshalCanonicalAndLegacy(t *testing.T) {
	taskID := uuid.New()
	wsID := uuid.New()
	repoID := uuid.New()

	t.Run("canonical snake_case payload", func(t *testing.T) {
		raw, err := json.Marshal(ReviewTaskPayload{
			TaskID:            taskID,
			WorkspaceID:       wsID,
			RepositoryID:      repoID,
			Provider:          models.ProviderGitHub,
			RepoNamespace:     "acme/core",
			PullRequestNumber: 16,
			InstallationID:    9988,
			HeadSHA:           "head123",
			BaseSHA:           "base123",
			Sender:            "alice",
			Title:             "Fix critical race",
			RawDiff:           "diff --git a/main.go b/main.go\n+func ok() {}\n",
			Manual:            true,
		})
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}

		var got ReviewTaskPayload
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if got.TaskID != taskID || got.EventID != taskID {
			t.Fatalf("expected task/event id %s, got task=%s event=%s", taskID, got.TaskID, got.EventID)
		}
		if got.PullRequestNumber != 16 || got.RepoNamespace != "acme/core" {
			t.Fatalf("unexpected repo/pr fields: %+v", got)
		}
		if got.Title != "Fix critical race" || !got.Manual || got.RawDiff == "" {
			t.Fatalf("expected extended review fields to round-trip, got: %+v", got)
		}
	})

	t.Run("legacy PascalCase ExecutionTask payload", func(t *testing.T) {
		raw := []byte(`{
			"ReviewID":"` + taskID.String() + `",
			"WorkspaceID":"` + wsID.String() + `",
			"RepositoryID":"` + repoID.String() + `",
			"RepoNamespace":"Santosh-Prasad-Verma/ScanDrix",
			"PullNumber":16,
			"Title":"PR #16",
			"HeadSHA":"abc123",
			"BaseSHA":"def456",
			"Author":"tarun",
			"RawDiff":"diff --git a/a.go b/a.go\n+x\n",
			"InstallationID":123456,
			"Manual":true,
			"Provider":"github"
		}`)

		var got ReviewTaskPayload
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("legacy unmarshal failed: %v", err)
		}
		if got.TaskID != taskID || got.EventID != taskID {
			t.Fatalf("expected legacy ReviewID mapped to TaskID/EventID %s, got %s/%s", taskID, got.TaskID, got.EventID)
		}
		if got.WorkspaceID != wsID || got.RepositoryID != repoID {
			t.Fatalf("expected workspace/repo mapped, got %+v", got)
		}
		if got.PullRequestNumber != 16 || got.Sender != "tarun" || got.Title != "PR #16" || !got.Manual {
			t.Fatalf("expected legacy PR metadata mapped, got %+v", got)
		}
		if got.Provider != models.ProviderGitHub || got.InstallationID != 123456 || got.RawDiff == "" {
			t.Fatalf("expected provider/installation/diff mapped, got %+v", got)
		}
	})
}
