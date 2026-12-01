package review_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review"
)

type mockCommentPublisher struct {
	replies []string
}

func (m *mockCommentPublisher) CreateCommentReply(ctx context.Context, owner, repo string, pullNumber int, commentID int64, body string) error {
	m.replies = append(m.replies, body)
	return nil
}

func TestDiscussionOrchestrator(t *testing.T) {
	ctx := context.Background()
	var capturedBody string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		rawBytes, _ := json.Marshal(payload)
		capturedBody = string(rawBytes)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "chatcmpl-discussion-test",
			"object": "chat.completion",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": `{"summary":"Use parameterized SQL placeholders instead of interpolating id directly into the query.","findings":[]}`,
					},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer llmSrv.Close()

	mockPub := &mockCommentPublisher{}
	aiGateway := llm.NewGateway("", "", "", llmSrv.URL)
	orchestrator := review.NewDiscussionOrchestrator(aiGateway, mockPub)

	// 1. Comment not mentioning the bot
	ignoredEvent := review.PRCommentDiscussionEvent{
		EventID:       uuid.New(),
		RepoNamespace: "acme/service",
		PullNumber:    10,
		CommentID:     101,
		Author:        "bob",
		CommentBody:   "Looks good to me, LGTM!",
	}
	handled, err := orchestrator.HandleComment(ctx, ignoredEvent)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if handled {
		t.Error("expected ignored comment not to be handled")
	}
	if len(mockPub.replies) != 0 {
		t.Errorf("expected 0 replies, got %d", len(mockPub.replies))
	}

	// 2. Comment invoking @drixy
	invokedEvent := review.PRCommentDiscussionEvent{
		EventID:       uuid.New(),
		RepoNamespace: "acme/service",
		PullNumber:    10,
		CommentID:     102,
		Author:        "alice",
		CommentBody:   "@drixy why is this query reported as dangerous?",
		FilePath:      "db.go",
		DiffHunk:      "+ db.Query(fmt.Sprintf(\"SELECT * FROM users WHERE id = '%s'\", id))",
	}
	handled, err = orchestrator.HandleComment(ctx, invokedEvent)
	if err != nil {
		t.Fatalf("unexpected error handling bot mention: %v", err)
	}
	if !handled {
		t.Error("expected bot mention to be handled")
	}
	if len(mockPub.replies) != 1 {
		t.Fatalf("expected 1 reply, got %d", len(mockPub.replies))
	}
	reply := mockPub.replies[0]
	if !strings.Contains(reply, "Drixy") || !strings.Contains(reply, "@alice") || !strings.Contains(reply, "parameterized SQL placeholders") {
		t.Errorf("unexpected reply body: %s", reply)
	}
	if !strings.Contains(capturedBody, "untrusted_comment_question_") || !strings.Contains(capturedBody, "untrusted_diff_hunk_") {
		t.Errorf("expected discussion prompt to encapsulate comment and diff inside nonce-salted untrusted delimiters, got: %s", capturedBody)
	}

	// 3. Backward compatible comment invoking @scandrix
	scandrixEvent := review.PRCommentDiscussionEvent{
		EventID:       uuid.New(),
		RepoNamespace: "acme/service",
		PullNumber:    10,
		CommentID:     103,
		Author:        "bob",
		CommentBody:   "@scandrix please inspect this logic",
		FilePath:      "main.go",
	}
	handled, err = orchestrator.HandleComment(ctx, scandrixEvent)
	if err != nil || !handled {
		t.Errorf("expected @scandrix alias to be handled, err: %v", err)
	}

	// 4. Upstream LLM failure must return an explicit error instead of publishing a fake comment
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"upstream unavailable"}}`, http.StatusBadGateway)
	}))
	defer failSrv.Close()
	failPub := &mockCommentPublisher{}
	failOrch := review.NewDiscussionOrchestrator(llm.NewGateway("", "", "", failSrv.URL), failPub)
	handledFail, failErr := failOrch.HandleComment(ctx, invokedEvent)
	if failErr == nil {
		t.Fatal("expected HandleComment to fail loudly when LLM fails, got nil error")
	}
	if handledFail || len(failPub.replies) != 0 {
		t.Fatalf("expected no fake fallback reply when LLM fails, handled=%v replies=%d", handledFail, len(failPub.replies))
	}
}
