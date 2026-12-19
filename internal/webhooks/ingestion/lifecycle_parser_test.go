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

func TestWebhookParser_DetectsForkAndSourceBranchAcrossProviders(t *testing.T) {
	parser := ingestion.NewWebhookParser()

	ghFork, err := parser.Parse(models.ProviderGitHub, "pull_request", []byte(`{
		"action": "opened",
		"number": 9,
		"pull_request": {
			"number": 9,
			"head": {"sha": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "ref": "fork-fix", "repo": {"full_name": "outsider/webapp", "fork": true}},
			"base": {"sha": "1111111111111111111111111111111111111111", "ref": "main", "repo": {"full_name": "acme/webapp"}}
		},
		"repository": {"full_name": "acme/webapp"}
	}`))
	if err != nil || !ghFork.IsFork || ghFork.HeadBranch != "fork-fix" || ghFork.BaseBranch != "main" {
		t.Fatalf("unexpected GitHub fork parse: event=%+v err=%v", ghFork, err)
	}

	bbFork, err := parser.Parse(models.ProviderBitbucket, "pullrequest:created", []byte(`{
		"pullrequest": {
			"id": 15,
			"title": "fork pr",
			"source": {"branch": {"name": "attacker-branch"}, "commit": {"hash": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}, "repository": {"full_name": "attacker/webapp"}},
			"destination": {"branch": {"name": "main"}, "repository": {"full_name": "acme/webapp"}}
		},
		"repository": {"full_name": "acme/webapp"}
	}`))
	if err != nil || !bbFork.IsFork || bbFork.HeadBranch != "attacker-branch" {
		t.Fatalf("unexpected Bitbucket fork parse: event=%+v err=%v", bbFork, err)
	}

	bbSame, err := parser.Parse(models.ProviderBitbucket, "pullrequest:created", []byte(`{
		"pullrequest": {
			"id": 16,
			"title": "internal pr",
			"source": {"branch": {"name": "feat/clean"}, "commit": {"hash": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}, "repository": {"full_name": "acme/webapp"}},
			"destination": {"branch": {"name": "main"}, "repository": {"full_name": "acme/webapp"}}
		},
		"repository": {"full_name": "acme/webapp"}
	}`))
	if err != nil || bbSame.IsFork || bbSame.HeadBranch != "feat/clean" {
		t.Fatalf("unexpected Bitbucket same-repo parse: event=%+v err=%v", bbSame, err)
	}
}
