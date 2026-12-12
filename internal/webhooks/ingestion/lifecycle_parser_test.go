package ingestion_test

import (
	"testing"

	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
)

func TestGitHubWebhookParserExtractsInstallationAndLifecycle(t *testing.T) {
	parser := ingestion.NewWebhookParser()

	prEvent, err := parser.Parse(models.ProviderGitHub, "pull_request", []byte(`{
		"action": "opened",
		"number": 42,
		"installation": {"id": 987654321},
		"pull_request": {
			"number": 42,
			"title": "feat: add oauth",
			"head": {"sha": "abc123"},
			"base": {"sha": "def456"},
			"user": {"login": "octocat"}
		},
		"repository": {"full_name": "acme/webapp"}
	}`))
	if err != nil {
		t.Fatalf("Parse pull_request failed: %v", err)
	}
	if prEvent.InstallationID != 987654321 || prEvent.PullRequestNumber != 42 || prEvent.RepoNamespace != "acme/webapp" {
		t.Fatalf("unexpected pull_request parsed event: %+v", prEvent)
	}

	installEvent, err := parser.Parse(models.ProviderGitHub, "installation", []byte(`{
		"action": "created",
		"installation": {"id": 112233, "account": {"login": "acme"}},
		"repositories": [{"full_name": "acme/api"}, {"full_name": "acme/web"}],
		"sender": {"login": "admin"}
	}`))
	if err != nil {
		t.Fatalf("Parse installation failed: %v", err)
	}
	if installEvent.Action != ingestion.ActionInstallationCreated || installEvent.InstallationID != 112233 || len(installEvent.Repositories) != 2 {
		t.Fatalf("unexpected installation event: %+v", installEvent)
	}

	removedEvent, err := parser.Parse(models.ProviderGitHub, "installation_repositories", []byte(`{
		"action": "removed",
		"installation": {"id": 112233, "account": {"login": "acme"}},
		"repositories_removed": [{"full_name": "acme/old"}],
		"sender": {"login": "admin"}
	}`))
	if err != nil {
		t.Fatalf("Parse installation_repositories failed: %v", err)
	}
	if removedEvent.Action != ingestion.ActionReposRemoved || len(removedEvent.Repositories) != 1 || removedEvent.Repositories[0] != "acme/old" {
		t.Fatalf("unexpected installation_repositories event: %+v", removedEvent)
	}
}
