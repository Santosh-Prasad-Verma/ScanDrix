package ide

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/review/diff"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

func TestRedisStreamReplayAndTerminalComplete(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	ctx := context.Background()
	reviewID := uuid.NewString()

	id1, err := PublishStreamEvent(ctx, rdb, reviewID, "progress", map[string]any{"stage": "queued"}, time.Minute)
	require.NoError(t, err)
	require.NotEmpty(t, id1)

	_, err = PublishStreamEvent(ctx, rdb, reviewID, "finding", map[string]any{"id": "f1", "title": "Bug"}, time.Minute)
	require.NoError(t, err)
	_, err = PublishStreamEvent(ctx, rdb, reviewID, "complete", map[string]any{"status": "COMPLETED"}, time.Minute)
	require.NoError(t, err)

	// Reconnect using Last-Event-ID = id1 should replay only finding + complete.
	req := httptest.NewRequest(http.MethodGet, "/v1/ide/reviews/"+reviewID+"/stream", nil)
	req.Header.Set("Last-Event-ID", id1)
	rec := httptest.NewRecorder()

	ServeRedisStreamSSE(rec, req, rdb, reviewID)

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	require.NotContains(t, body, `"stage":"queued"`)
	require.Contains(t, body, "event: finding")
	require.Contains(t, body, "event: complete")
}

func TestWorkerExecutorStreamsDeterministicRulesAndCompletes(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	require.NoError(t, err)

	exec := NewWorkerExecutor(nil, cache.NewClientFromRedis(rdb), nil, evaluator, ConfigFromEnv())
	reviewID := uuid.NewString()
	wsID := uuid.NewString()

	err = exec.ExecuteJob(context.Background(), OutboxJobPayload{
		ReviewID:    reviewID,
		WorkspaceID: wsID,
		UserID:      uuid.NewString(),
		Request: CreateReviewRequest{
			RepoRemote: "https://github.com/acme/demo.git",
			Branch:     "feat/test",
			Scope:      "uncommitted",
			Files: []ReviewFile{
				{
					Path:   "src/app.ts",
					Status: "M",
					SHA256: "abc",
					Diff:   "--- a/src/app.ts\n+++ b/src/app.ts\n@@ -1,2 +1,3 @@\n export function run(x: any) {\n+  eval(x);\n }\n",
				},
			},
		},
	})
	require.NoError(t, err)

	msgs, err := rdb.XRange(context.Background(), streamRedisKey(reviewID), "-", "+").Result()
	require.NoError(t, err)
	require.NotEmpty(t, msgs)

	lastEvent, _ := msgs[len(msgs)-1].Values["event"].(string)
	require.Equal(t, "complete", lastEvent)
}

func TestCreateReviewValidationAndCancellation(t *testing.T) {
	handler := NewReviewHandler(nil, nil, ConfigFromEnv())
	req := httptest.NewRequest(http.MethodPost, "/v1/ide/reviews", bytes.NewBufferString(`{}`))
	rec := httptest.NewRecorder()
	handler.HandleCreateReview(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	require.Contains(t, validateReviewRequest(&CreateReviewRequest{Scope: "invalid"}), "scope must be")
	require.Contains(t, validateReviewRequest(&CreateReviewRequest{
		Scope: "all",
		Files: []ReviewFile{{Path: "../secret.env"}},
	}), "invalid file path")
	require.Contains(t, validateReviewRequest(&CreateReviewRequest{
		Scope:     "all",
		RuleFiles: []RepoRuleFile{{Path: "../../etc/passwd", Content: "x"}},
		Files:     []ReviewFile{{Path: "src/index.ts", Status: "M", SHA256: "abc", Diff: "+a"}},
	}), "invalid rule file path")
	require.Empty(t, validateReviewRequest(&CreateReviewRequest{
		Scope: "uncommitted",
		Files: []ReviewFile{{Path: "src/index.ts", Status: "M", SHA256: "abc", Diff: "+a"}},
	}))

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	reviewID := uuid.NewString()
	require.NoError(t, MarkStreamCancelled(context.Background(), rdb, reviewID))
	require.True(t, IsStreamCancelled(context.Background(), rdb, reviewID))

	exec := NewWorkerExecutor(nil, cache.NewClientFromRedis(rdb), nil, nil, ConfigFromEnv())
	err = exec.ExecuteJob(context.Background(), OutboxJobPayload{
		ReviewID:    reviewID,
		WorkspaceID: uuid.NewString(),
		UserID:      uuid.NewString(),
		Request: CreateReviewRequest{
			Scope: "uncommitted",
			Files: []ReviewFile{{Path: "src/app.ts", Diff: "+eval(x)"}},
		},
	})
	require.NoError(t, err)

	// Cancelled review must not emit complete events after cancellation.
	msgs, err := rdb.XRange(context.Background(), streamRedisKey(reviewID), "-", "+").Result()
	require.NoError(t, err)
	require.Empty(t, msgs)

	_ = models.RoleViewer
	_ = auth.WorkspaceContextKey
	_ = json.NewDecoder(strings.NewReader("{}"))
}

func TestBuildReviewBatchesRespectsFileAndByteCaps(t *testing.T) {
	files := []ReviewFile{
		{Path: "a.go", Diff: strings.Repeat("a", 30)},
		{Path: "b.go", Diff: strings.Repeat("b", 30)},
		{Path: "c.go", Diff: strings.Repeat("c", 30)},
		{Path: "d.go", Diff: strings.Repeat("d", 70)},
	}
	batches := buildReviewBatches(files, 2, 70)
	require.Len(t, batches, 3)
	require.Len(t, batches[0], 2)
	require.Len(t, batches[1], 1)
	require.Len(t, batches[2], 1)
}

func TestIsAllowedRedirectURI(t *testing.T) {
	t.Setenv("IDE_OAUTH_ALLOWED_REDIRECT_URIS", "")
	handler := NewAuthHandler(nil, nil, nil, ConfigFromEnv())

	allowed := []string{
		"vscode://scandrix.scandrix-vscode/auth",
		"vscode-insiders://scandrix.scandrix-vscode/auth",
		"cursor://scandrix.scandrix-vscode/auth",
		"windsurf://scandrix.scandrix-vscode/auth",
		"vscodium://scandrix.scandrix-vscode/auth",
		"antigravity://scandrix.scandrix-vscode/auth",
		"antigravity-ide://scandrix.scandrix-vscode/auth",
		"kiro://scandrix.scandrix-vscode/auth",
		"trae://scandrix.scandrix-vscode/auth",
		"http://127.0.0.1:54321/callback",
		"http://localhost:54321/callback",
	}
	for _, uri := range allowed {
		require.True(t, handler.isAllowedRedirectURI(uri), "expected allowed URI: %s", uri)
	}

	rejected := []string{
		"",
		"javascript:alert(1)",
		"https://evil.example/callback",
		"antigravity-ide://other.extension/auth",
		"antigravity-ide://scandrix.scandrix-vscode/other",
		"http://127.0.0.1/callback",
		"http://user:pass@127.0.0.1:54321/callback",
		"http://127.0.0.1:54321/other",
	}
	for _, uri := range rejected {
		require.False(t, handler.isAllowedRedirectURI(uri), "expected rejected URI: %s", uri)
	}
}

func TestFilterIDENoiseDropsUnanchoredAndDuplicateFindings(t *testing.T) {
	rawDiff := "diff --git a/src/shell.go b/src/shell.go\n--- a/src/shell.go\n+++ b/src/shell.go\n@@ -1,2 +1,3 @@\n func run(userInput string) {\n+\tcmd := exec.Command(\"bash\", \"-c\", userInput)\n }\n"
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	require.NoError(t, err)

	records := []database.IDEFindingRecord{
		{ID: uuid.New(), FilePath: "src/shell.go", StartLine: 2, EndLine: 2, Severity: "HIGH", Category: "Security", Title: "Command Injection"},
		{ID: uuid.New(), FilePath: "src/shell.go", StartLine: 2, EndLine: 2, Severity: "HIGH", Category: "Security", Title: "Command Injection"},
		{ID: uuid.New(), FilePath: "src/shell.go", StartLine: 999, EndLine: 999, Severity: "MEDIUM", Category: "Bug", Title: "Hallucinated line"},
	}
	kept := filterIDENoise("r-noise", patches, records)
	require.Len(t, kept, 1)
	require.Equal(t, 2, kept[0].StartLine)
	require.Equal(t, "Command Injection", kept[0].Title)
}
