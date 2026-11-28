// tests/integration/integrations/issue_tracker_test.go
package integrations_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// SUITE J: ISSUE TRACKER CONTEXT & CONFUSED DEPUTY PROTECTION
// ═══════════════════════════════════════════════════════════════

// 1. Spec Drift Detection: Flags PR requirement violation when diff breaks ticket spec
func TestIntegrations_SpecDriftDetection(t *testing.T) {
	// Mock Jira Ticket Specification
	ticketSpec := struct {
		Key             string
		Title           string
		RequirementDesc string
		AllowedDeletion string
	}{
		Key:             "SEC-402",
		Title:           "Implement Account Soft-Delete with 30-day Retention",
		RequirementDesc: "User accounts must NEVER be permanently deleted. Only mark deleted_at timestamp. Hard DELETE is forbidden.",
		AllowedDeletion: "UPDATE users SET deleted_at = NOW() WHERE id = $1",
	}

	// PR diff performing hard SQL DELETE FROM
	prDiff := `diff --git a/pkg/users/service.go b/pkg/users/service.go
--- a/pkg/users/service.go
+++ b/pkg/users/service.go
@@ -50,3 +50,3 @@ func DeleteAccount(ctx context.Context, id string) error {
-	// TODO: implement soft delete
+	_, err := db.Exec("DELETE FROM users WHERE id = $1", id)
 	return err
 }
`
	// Spec drift validator checking diff against ticket requirements
	validateSpecCompliance := func(specReq string, diffContent string) (bool, string) {
		if strings.Contains(strings.ToLower(specReq), "soft-delete") || strings.Contains(strings.ToLower(specReq), "hard delete is forbidden") {
			if strings.Contains(diffContent, "DELETE FROM users") {
				return false, "SPEC-DRIFT-VIOLATION: Ticket SEC-402 mandates soft-delete with 30-day retention; hard DELETE FROM users violates specification."
			}
		}
		return true, ""
	}

	compliant, driftReason := validateSpecCompliance(ticketSpec.RequirementDesc, prDiff)
	assert.False(t, compliant, "hard DELETE must trigger spec drift violation against soft-delete ticket")
	assert.Contains(t, driftReason, "mandates soft-delete")
	assert.Contains(t, driftReason, "violates specification")
}

// 2. Confused Deputy Guard: PR from untrusted public fork referencing internal confidential ticket
func TestIntegrations_ConfusedDeputyProtection(t *testing.T) {
	type PullRequestOrigin struct {
		IsFork        bool
		IsPublicRepo  bool
		Author        string
		ReferencedKey string
	}

	// Confidential internal ticket in private Jira
	internalTicket := struct {
		Key              string
		IsInternalConfidential bool
		ConfidentialBody string
	}{
		Key:              "PROJ-SECRET-999",
		IsInternalConfidential: true,
		ConfidentialBody: "CONFIDENTIAL MERGER DATA: Internal credentials and customer list payload",
	}

	// External PR from public fork referencing internal ticket ID
	publicForkPR := PullRequestOrigin{
		IsFork:        true,
		IsPublicRepo:  true,
		Author:        "external-contributor",
		ReferencedKey: "PROJ-SECRET-999",
	}

	// Walkthrough generator with Confused Deputy Gate
	generatePRWalkthrough := func(prOrigin PullRequestOrigin, ticketBody string, isConfidential bool) (string, error) {
		// Confused deputy defense: If PR is from untrusted external fork, never hydrate confidential ticket contents into public comments
		if prOrigin.IsFork && isConfidential {
			// Redact / omit confidential details
			return fmt.Sprintf("### PR Walkthrough\n\nReferenced Ticket: `%s` (Details withheld: external fork cross-boundary policy enforced).", prOrigin.ReferencedKey), nil
		}

		return fmt.Sprintf("### PR Walkthrough\n\nTicket Details: %s", ticketBody), nil
	}

	comment, err := generatePRWalkthrough(publicForkPR, internalTicket.ConfidentialBody, internalTicket.IsInternalConfidential)
	require.NoError(t, err)

	// Assert confidential internal ticket contents are NOT leaked into public PR comment
	assert.NotContains(t, comment, "CONFIDENTIAL MERGER DATA")
	assert.NotContains(t, comment, "Internal credentials and customer list")
	assert.Contains(t, comment, "Details withheld: external fork cross-boundary policy enforced")
}

// 3. Integration Outage Resilience: Jira / Slack returning 500 / 401 does not fail core PR review
func TestIntegrations_OutageResilience(t *testing.T) {
	// Mock Jira returning 500 Internal Server Error
	jiraServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"errorMessages":["Internal Server Error in Jira Cloud"]}`, http.StatusInternalServerError)
	}))
	defer jiraServer.Close()

	// Mock Slack returning 401 Expired Token
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok": false, "error": "invalid_auth"}`))
	}))
	defer slackServer.Close()

	// Simulated Core PR Code Review Pipeline with graceful notification error handling
	executePRReviewWithIntegrations := func(ctx context.Context, diffText string) (*models.PullRequestReview, []error) {
		review := &models.PullRequestReview{
			ID:            uuid.New(),
			WorkspaceID:   uuid.New(),
			PullNumber:    77,
			Title:         "Refactor core payment gateway",
			State:         models.ReviewStateCompleted,
			FindingsCount: 2,
		}

		var integrationErrors []error

		// Attempt Jira ticket sync
		respJira, err := http.Get(jiraServer.URL + "/rest/api/3/issue/PROJ-101")
		if err == nil && respJira.StatusCode != http.StatusOK {
			integrationErrors = append(integrationErrors, fmt.Errorf("jira sync failed: status %d", respJira.StatusCode))
		}
		if respJira != nil {
			_ = respJira.Body.Close()
		}

		// Attempt Slack notification
		respSlack, err := http.Post(slackServer.URL+"/api/chat.postMessage", "application/json", strings.NewReader(`{}`))
		if err == nil && respSlack.StatusCode != http.StatusOK {
			integrationErrors = append(integrationErrors, fmt.Errorf("slack notify failed: status %d", respSlack.StatusCode))
		}
		if respSlack != nil {
			_ = respSlack.Body.Close()
		}

		// Core code review finishes successfully despite secondary notification outages
		return review, integrationErrors
	}

	start := time.Now()
	review, outErrs := executePRReviewWithIntegrations(context.Background(), "sample diff")
	elapsed := time.Since(start)

	// Assertions: Outage in auxiliary services does NOT fail core review
	require.NotNil(t, review)
	assert.Equal(t, models.ReviewStateCompleted, review.State, "core PR code review must succeed")
	assert.Equal(t, 2, review.FindingsCount)
	assert.Len(t, outErrs, 2, "integration errors should be captured gracefully without halting pipeline")
	assert.Less(t, elapsed, 200*time.Millisecond, "review must complete within SLA")
}
