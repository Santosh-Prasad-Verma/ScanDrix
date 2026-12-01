package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIssueCommentsAndPullReview(t *testing.T) {
	var createdBody, updatedBody, reviewEvent string
	var createdCalls, updatedCalls, reviewCalls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/core/issues/16/comments":
			createdCalls++
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdBody = body["body"]
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":987654}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/core/issues/comments/987654":
			updatedCalls++
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			updatedBody = body["body"]
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":987654}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/core/pulls/16/reviews":
			reviewCalls++
			var body PullReviewSubmission
			_ = json.NewDecoder(r.Body).Decode(&body)
			reviewEvent = body.Event
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":555}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClientWithBaseURL(srv.URL, "ghs_test_token", srv.Client())
	ctx := context.Background()

	id, err := client.CreateIssueComment(ctx, "acme", "core", 16, "Reviewing...")
	if err != nil {
		t.Fatalf("CreateIssueComment failed: %v", err)
	}
	if id != 987654 || createdCalls != 1 || createdBody != "Reviewing..." {
		t.Fatalf("unexpected create result id=%d calls=%d body=%q", id, createdCalls, createdBody)
	}

	if err := client.UpdateIssueComment(ctx, "acme", "core", id, "Final Summary"); err != nil {
		t.Fatalf("UpdateIssueComment failed: %v", err)
	}
	if updatedCalls != 1 || updatedBody != "Final Summary" {
		t.Fatalf("unexpected update result calls=%d body=%q", updatedCalls, updatedBody)
	}

	err = client.SubmitPullRequestReview(ctx, "acme", "core", 16, PullReviewSubmission{
		CommitID: "abc123",
		Body:     "Report",
		Event:    "COMMENT",
		Comments: []ReviewCommentPayload{{Path: "main.go", Line: 10, Side: "RIGHT", Body: "Fix nil check"}},
	})
	if err != nil {
		t.Fatalf("SubmitPullRequestReview failed: %v", err)
	}
	if reviewCalls != 1 || reviewEvent != "COMMENT" {
		t.Fatalf("unexpected review submission calls=%d event=%q", reviewCalls, reviewEvent)
	}
}
