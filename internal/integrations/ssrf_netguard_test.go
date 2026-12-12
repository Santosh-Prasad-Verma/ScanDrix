package integrations_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/scandrix/backend/internal/integrations/discord"
	"github.com/scandrix/backend/internal/integrations/gitlab"
	"github.com/scandrix/backend/internal/integrations/jira"
	"github.com/scandrix/backend/internal/integrations/pm"
	"github.com/scandrix/backend/internal/integrations/slack"
	"github.com/scandrix/backend/internal/integrations/teams"
	"github.com/scandrix/backend/internal/integrations/zoho"
	"github.com/scandrix/backend/internal/platform/ipintel"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntegrationClients_BlockSSRFTargetsWithoutDialing(t *testing.T) {
	var hits atomic.Int32
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer sentinel.Close()

	ctx := context.Background()
	finding := models.CodeFinding{
		Title:     "Test SSRF Guard",
		Severity:  models.SeverityCritical,
		FilePath:  "main.go",
		StartLine: 1,
	}

	unsafeURLs := []string{
		sentinel.URL,
		"http://169.254.169.254/latest/meta-data",
		"https://10.0.1.5/internal",
		"http://127.0.0.1:8080/internal",
	}

	for _, u := range unsafeURLs {
		t.Run("jira_"+u, func(t *testing.T) {
			c := jira.NewClient(u, "user@acme.com", "token")
			_, err := c.CreateFindingIssue(ctx, "SEC", finding)
			require.Error(t, err)
		})

		t.Run("zoho_"+u, func(t *testing.T) {
			c := zoho.NewClient(zoho.Config{
				ClientID:     "cid",
				ClientSecret: "csec",
				RefreshToken: "rtok",
				AccountsURL:  u,
				APIDomain:    u,
			})
			_, err := c.UpsertLead(ctx, zoho.Lead{Email: "user@acme.com", LastName: "User"})
			require.Error(t, err)
		})

		t.Run("zoho_desk_"+u, func(t *testing.T) {
			c := zoho.NewDeskClient(zoho.DeskConfig{
				OrgID:        "600123",
				DepartmentID: "9001",
				ClientID:     "cid",
				ClientSecret: "csec",
				RefreshToken: "rtok",
				AccountsURL:  u,
				APIDomain:    u,
			})
			_, err := c.CreateTicket(ctx, zoho.DeskTicketRequest{
				Subject: "SSRF test",
				Email:   "user@acme.com",
			})
			require.Error(t, err)
		})

		t.Run("bigdatacloud_"+u, func(t *testing.T) {
			c := ipintel.NewBigDataCloudClient(ipintel.BigDataCloudConfig{
				APIKey:  "bdc_key",
				BaseURL: u,
			})
			_, err := c.AssessIP(ctx, "8.8.8.8")
			require.Error(t, err)
		})

		t.Run("slack_notifier_"+u, func(t *testing.T) {
			n := slack.NewNotifier(u)
			err := n.PostReviewSummary(ctx, "acme/repo", 1, "PR", []models.CodeFinding{finding})
			require.Error(t, err)
		})

		t.Run("slack_respond_"+u, func(t *testing.T) {
			err := slack.RespondToSlackURL(ctx, u, map[string]any{"text": "hi"})
			require.Error(t, err)
		})

		t.Run("discord_notifier_"+u, func(t *testing.T) {
			n := discord.NewNotifier(u)
			err := n.PostReviewSummary(ctx, "acme/repo", 1, "PR", []models.CodeFinding{finding})
			require.Error(t, err)
		})

		t.Run("teams_notifier_"+u, func(t *testing.T) {
			n := teams.NewNotifier(u)
			err := n.PostReviewSummary(ctx, "acme/repo", 1, "PR", []models.CodeFinding{finding})
			require.Error(t, err)
		})

		t.Run("pm_jira_"+u, func(t *testing.T) {
			a := pm.NewJiraAdapter(u, "user@acme.com", "token")
			_, err := a.CreateIssue(ctx, pm.IssueCreationRequest{ProjectKey: "SEC", Title: "T"})
			require.Error(t, err)
		})

		t.Run("pm_azure_boards_"+u, func(t *testing.T) {
			a := pm.NewAzureBoardsAdapter(u, "org", "pat")
			_, err := a.CreateIssue(ctx, pm.IssueCreationRequest{ProjectKey: "PROJ", Title: "T"})
			require.Error(t, err)
		})

		t.Run("gitlab_"+u, func(t *testing.T) {
			c := gitlab.NewClient(u, "token")
			_, err := c.FetchMergeRequestDiff(ctx, "group/proj", 1)
			require.Error(t, err)
		})
	}

	// Verify slack.RespondToSlackURL also rejects non-Slack public hosts
	err := slack.RespondToSlackURL(ctx, "https://evil.example.com/callback", map[string]any{"text": "hi"})
	require.Error(t, err)

	assert.Zero(t, hits.Load(), "no SSRF client should ever dial the sentinel server")
}
