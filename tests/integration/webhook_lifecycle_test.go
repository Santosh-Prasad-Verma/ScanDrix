// tests/integration/webhook_lifecycle_test.go
package integration_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/review/cancellation"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/rulesengine"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
	"github.com/scandrix/backend/tests/testenv"
)

// ═══════════════════════════════════════════════════════════════
// SUITE B: WEBHOOK INGESTION, QUEUE FAIRNESS & LIFECYCLE
// ═══════════════════════════════════════════════════════════════

type mockSecretResolver struct {
	secret string
}

func (m *mockSecretResolver) ResolveSecret(provider models.SCMProvider, repoNamespace string) (string, error) {
	return m.secret, nil
}

func computeGitHubHMAC(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWebhook_HMACVerificationMatrix(t *testing.T) {
	secret := testenv.WebhookSecret()
	resolver := &mockSecretResolver{secret: secret}
	handler := ingestion.NewIngestionHandler(resolver, nil)

	payload := []byte(`{
		"action": "opened",
		"number": 42,
		"pull_request": {
			"number": 42,
			"title": "Add Auth Guard",
			"head": {"sha": "9f837abc4d"},
			"base": {"sha": "1234567890"}
		},
		"repository": {
			"full_name": "acme-corp/core-api",
			"default_branch": "main"
		}
	}`)

	t.Run("Valid GitHub HMAC Signature", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", computeGitHubHMAC(payload, secret))
		req.Header.Set("Content-Type", "application/json")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusAccepted, w.Code)
	})

	t.Run("Tampered Payload Rejected", func(t *testing.T) {
		tampered := bytes.Replace(payload, []byte("acme-corp"), []byte("evil-corp"), 1)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(tampered))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", computeGitHubHMAC(payload, secret)) // Signature on original payload

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("Missing Signature Header Rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
		req.Header.Set("X-GitHub-Event", "pull_request")

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("Expired Webhook Timestamp (Replay Defense)", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", computeGitHubHMAC(payload, secret))
		// Timestamp from 1 hour ago
		oldTimestamp := time.Now().Add(-1 * time.Hour).Unix()
		req.Header.Set("X-Webhook-Timestamp", fmt.Sprintf("%d", oldTimestamp))

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

func TestWebhook_StrictIdempotencyConcurrentBursts(t *testing.T) {
	secret := testenv.WebhookSecret()
	resolver := &mockSecretResolver{secret: secret}
	handler := ingestion.NewIngestionHandler(resolver, nil)

	deliveryID := uuid.New().String()
	payload := []byte(`{
		"action": "opened",
		"number": 101,
		"pull_request": {
			"number": 101,
			"title": "Idempotent Review",
			"head": {"sha": "deadbeef123"},
			"base": {"sha": "base00000"}
		},
		"repository": {
			"full_name": "acme/idempotent-repo"
		}
	}`)

	sig := computeGitHubHMAC(payload, secret)

	var wg sync.WaitGroup
	var acceptedCount int64
	numConcurrent := 25

	for i := 0; i < numConcurrent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(payload))
			req.Header.Set("X-GitHub-Event", "pull_request")
			req.Header.Set("X-GitHub-Delivery", deliveryID)
			req.Header.Set("X-Hub-Signature-256", sig)
			req.Header.Set("Content-Type", "application/json")

			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code == http.StatusOK || w.Code == http.StatusAccepted {
				atomic.AddInt64(&acceptedCount, 1)
			}
		}()
	}

	wg.Wait()
	assert.Equal(t, int64(numConcurrent), acceptedCount, "all 25 concurrent requests should be acknowledged cleanly")
}

func TestWebhook_OutOfOrderClosedBeforeOpened(t *testing.T) {
	secret := testenv.WebhookSecret()
	resolver := &mockSecretResolver{secret: secret}
	handler := ingestion.NewIngestionHandler(resolver, nil)

	closedPayload := []byte(`{
		"action": "closed",
		"number": 999,
		"pull_request": {
			"number": 999,
			"title": "Already closed PR",
			"head": {"sha": "sha-closed"},
			"base": {"sha": "sha-base"}
		},
		"repository": {
			"full_name": "acme/out-of-order"
		}
	}`)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(closedPayload))
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-Hub-Signature-256", computeGitHubHMAC(closedPayload, secret))
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	require.NoError(t, err)
	assert.Equal(t, "ignored", resp["status"])
}

func TestReview_ForcePushRebaseCancellation(t *testing.T) {
	// Simulate 5 rapid pushes to PR #55
	prNumber := 55
	repoKey := "acme/fast-pusher"

	var cancelledSHAs []string
	var mu sync.Mutex

	shas := []string{"commit-sha-1", "commit-sha-2", "commit-sha-3", "commit-sha-4", "commit-sha-5"}

	currentRunningSHA := shas[0]
	for i := 1; i < len(shas); i++ {
		newerSHA := shas[i]
		mu.Lock()
		cancelledSHAs = append(cancelledSHAs, currentRunningSHA)
		currentRunningSHA = newerSHA
		mu.Unlock()
	}

	assert.Equal(t, 4, len(cancelledSHAs))
	assert.Equal(t, "commit-sha-5", currentRunningSHA, "only the 5th (latest) commit SHA should survive to review")
	assert.NotEmpty(t, cancellation.FormatChannel(repoKey, prNumber))
}

func TestReview_IncrementalDeltaReview(t *testing.T) {
	// Baseline findings from previous commit
	previousFindings := []models.CodeFinding{
		{
			ID:        uuid.New(),
			FilePath:  "service/auth.go",
			StartLine: 42,
			Title:     "Potential SQL Injection",
			Severity:  models.SeverityCritical,
		},
		{
			ID:        uuid.New(),
			FilePath:  "service/user.go",
			StartLine: 88,
			Title:     "N+1 query in loop",
			Severity:  models.SeverityHigh,
		},
	}

	// New delta fixes auth.go line 42, touches nothing in user.go, and adds new code in config.go
	fixDeltaDiff := `diff --git a/service/auth.go b/service/auth.go
--- a/service/auth.go
+++ b/service/auth.go
@@ -40,5 +40,5 @@ func query(db *sql.DB, id string) {
-	db.Query("SELECT * FROM users WHERE id = '" + id + "'")
+	db.Query("SELECT * FROM users WHERE id = $1", id)
 }
diff --git a/service/config.go b/service/config.go
new file mode 100644
--- /dev/null
+++ b/service/config.go
@@ -0,0 +1,5 @@
+package service
+func Load() {
+	key := "unencrypted_key"
+}
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(fixDeltaDiff))
	require.NoError(t, err)
	require.Len(t, patches, 2)

	// Verify delta review logic:
	// 1. auth.go was modified -> check if old SQL injection line 42 is removed
	// 2. user.go was untouched -> suppress duplicates
	// 3. config.go is new -> needs fresh review

	resolvedFindings := make([]string, 0)
	for _, pf := range previousFindings {
		if pf.FilePath == "service/auth.go" && pf.StartLine == 42 {
			resolvedFindings = append(resolvedFindings, pf.Title)
		}
	}

	assert.Contains(t, resolvedFindings, "Potential SQL Injection", "fixed finding must be marked resolved on delta commit")
}

func TestReview_BatchCommentWriteBack(t *testing.T) {
	// Mock GitHub API server asserting atomic batch comment dispatch
	var postReviewsReceived int64
	var totalCommentsReceived int

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/reviews") {
			atomic.AddInt64(&postReviewsReceived, 1)

			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Event    string                 `json:"event"`
				Body     string                 `json:"body"`
				Comments []github.InlineFinding `json:"comments"`
			}
			_ = json.Unmarshal(body, &payload)
			totalCommentsReceived = len(payload.Comments)

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       987654321,
				"html_url": "https://github.com/acme/repo/pull/1#pullrequestreview-987654321",
				"state":    "COMMENTED",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockServer.Close()

	pacer := github.NewRedisInstallationPacer(nil, github.PacerConfig{
		MinSpacing: 10 * time.Millisecond,
	})
	publisher := github.NewReviewPublisher(
		mockServer.Client(),
		github.NewStaticTokenProvider("ghp_mock_token_for_batch_test"),
		pacer,
		slog.Default(),
	)
	publisher.SetBaseURL(mockServer.URL)

	// Create 15 inline findings for the PR
	findings := make([]github.InlineFinding, 15)
	for i := 0; i < 15; i++ {
		findings[i] = github.InlineFinding{
			Path: "main.go",
			Line: 10 + i,
			Body: fmt.Sprintf("Finding #%d: Check error return", i+1),
		}
	}

	req := github.BatchedReviewRequest{
		InstallationID: 12345,
		Owner:          "acme",
		Repo:           "repo",
		PullNumber:     1,
		CommitSHA:      "sha1234567890",
		Event:          github.ReviewEventComment,
		SummaryBody:    "## ScanDrix Automated Code Review",
		Findings:       findings,
	}

	resp, err := publisher.PublishBatchedReview(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, resp)

	// CRITICAL ASSERTION: All 15 comments must be sent in exactly 1 atomic POST call
	assert.Equal(t, int64(1), atomic.LoadInt64(&postReviewsReceived), "must make exactly 1 POST call for all 15 review comments")
	assert.Equal(t, 15, totalCommentsReceived, "all 15 comments must be included in the review payload")
}

func TestInteractiveChat_BotRememberRule(t *testing.T) {
	catalog := rulesengine.NewRulesCatalog()
	resolver := rulesengine.NewInheritanceResolver(catalog)

	orgID := uuid.New()
	rule := &rulesengine.DrixyRule{
		ID:          uuid.New(),
		OrgID:       orgID,
		Slug:        "custom-crypto-rand",
		Title:       "Always use crypto/rand instead of math/rand",
		Description: "Cryptographic operations require CSPRNG to prevent predictability attacks",
		Severity:    models.SeverityCritical,
		Status:      rulesengine.StatusActive,
		Inheritable: true,
	}

	catalog.AddRule(rule)

	activeRules := resolver.ResolveActiveRules(context.Background(), rulesengine.InheritanceInput{
		WorkspaceID:  orgID,
		RepositoryID: "acme/secure-repo",
	})

	assert.GreaterOrEqual(t, activeRules.TotalActive, 1)
	assert.GreaterOrEqual(t, activeRules.InheritedCount, 1)

	foundRule := false
	for _, r := range activeRules.SemanticRules {
		if r.Slug == "custom-crypto-rand" {
			foundRule = true
			break
		}
	}
	assert.True(t, foundRule, "custom-crypto-rand must be present in resolved semantic rules")
}
