package controllers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
)

type stubWebhookEnqueueRepo struct {
	installations map[int64]uuid.UUID
	wsRepos       map[string]*models.TrackedRepository
	globalRepo    *models.TrackedRepository
	trackedCalls  []uuid.UUID
	insertedRevs  []*models.PullRequestReview
	insertedOut   []*models.OutboxRecord
}

func (s *stubWebhookEnqueueRepo) GetIntegrationConnectionByInstallationID(_ context.Context, installationID int64) (*models.IntegrationConnection, error) {
	wsID, ok := s.installations[installationID]
	if !ok {
		return nil, errors.New("not found")
	}
	return &models.IntegrationConnection{
		WorkspaceID:    wsID,
		Provider:       models.ProviderGitHub,
		InstallationID: installationID,
		IsConnected:    true,
	}, nil
}

func (s *stubWebhookEnqueueRepo) GetTrackedRepositoryByWorkspaceAndNamespace(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, namespacePath string) (*models.TrackedRepository, error) {
	if s.wsRepos != nil {
		if tr, ok := s.wsRepos[wsID.String()+":"+string(provider)+":"+namespacePath]; ok {
			return tr, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *stubWebhookEnqueueRepo) GetTrackedRepositoryByNamespace(_ context.Context, _ models.SCMProvider, _ string) (*models.TrackedRepository, error) {
	if s.globalRepo != nil {
		return s.globalRepo, nil
	}
	return nil, errors.New("not found")
}

func (s *stubWebhookEnqueueRepo) GetWorkspaceIDByRepoNamespace(_ context.Context, _, _ string) (uuid.UUID, error) {
	if s.globalRepo != nil {
		return s.globalRepo.WorkspaceID, nil
	}
	return uuid.Nil, errors.New("not found")
}

func (s *stubWebhookEnqueueRepo) TrackRepository(_ context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error) {
	s.trackedCalls = append(s.trackedCalls, wsID)
	tr := &models.TrackedRepository{
		ID:            uuid.New(),
		WorkspaceID:   wsID,
		Provider:      provider,
		ExternalID:    externalID,
		NamespacePath: namespacePath,
		DefaultBranch: defaultBranch,
		IsActive:      true,
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}
	if s.wsRepos == nil {
		s.wsRepos = make(map[string]*models.TrackedRepository)
	}
	s.wsRepos[wsID.String()+":"+string(provider)+":"+namespacePath] = tr
	return tr, nil
}

func (s *stubWebhookEnqueueRepo) IngestWebhookEventTx(_ context.Context, review *models.PullRequestReview, outbox *models.OutboxRecord) error {
	if review != nil {
		s.insertedRevs = append(s.insertedRevs, review)
	}
	if outbox != nil {
		s.insertedOut = append(s.insertedOut, outbox)
	}
	return nil
}

func (s *stubWebhookEnqueueRepo) InsertOutboxEvent(_ context.Context, event *models.OutboxRecord) error {
	if event != nil {
		s.insertedOut = append(s.insertedOut, event)
	}
	return nil
}

func TestEnqueueEventPrioritizesInstallationIDOverStaleNamespaceLookup(t *testing.T) {
	oldWS := uuid.New()
	newWS := uuid.New()
	repo := &stubWebhookEnqueueRepo{
		installations: map[int64]uuid.UUID{
			3188596239: newWS,
		},
		globalRepo: &models.TrackedRepository{
			ID:            uuid.New(),
			WorkspaceID:   oldWS,
			Provider:      models.ProviderGitHub,
			NamespacePath: "Santosh-Prasad-Verma/ScanDrix-website",
			IsActive:      true,
		},
	}

	svc := &WebhookEnqueueService{
		repo:     repo,
		outbox:   relay.NewOutboxStore(),
		verifier: ingestion.NewWebhookVerifier(),
		parser:   ingestion.NewWebhookParser(),
		resolver: ingestion.NewStaticSecretResolver(map[string]string{"github": "sec"}),
	}

	payload := []byte(`{
		"action": "opened",
		"number": 17,
		"installation": {"id": 3188596239},
		"repository": {"full_name": "Santosh-Prasad-Verma/ScanDrix-website", "default_branch": "main"},
		"pull_request": {
			"number": 17,
			"title": "Fix validation",
			"user": {"login": "Santosh-Prasad-Verma"},
			"head": {"sha": "abc1234", "ref": "fix"},
			"base": {"sha": "def5678", "ref": "main"}
		}
	}`)

	ev, err := svc.EnqueueEvent(context.Background(), models.ProviderGitHub, "pull_request", payload, EnqueueOptions{
		DeliveryID: "delivery-pr-17",
	})
	if err != nil {
		t.Fatalf("EnqueueEvent failed: %v", err)
	}
	if ev.WorkspaceID != newWS {
		t.Fatalf("expected WorkspaceID=%s from installation_id, got stale WorkspaceID=%s", newWS, ev.WorkspaceID)
	}
	if len(repo.trackedCalls) != 1 || repo.trackedCalls[0] != newWS {
		t.Fatalf("expected repository auto-tracked in newWS %s, got %+v", newWS, repo.trackedCalls)
	}
	if len(repo.insertedRevs) != 1 {
		t.Fatalf("expected 1 pull_request_review row, got %d", len(repo.insertedRevs))
	}
	if repo.insertedRevs[0].WorkspaceID != newWS {
		t.Fatalf("expected review row stored under newWS %s, got %s", newWS, repo.insertedRevs[0].WorkspaceID)
	}
	if len(repo.insertedOut) != 1 || repo.insertedOut[0].WorkspaceID != newWS {
		t.Fatalf("expected outbox row under newWS %s, got %+v", newWS, repo.insertedOut)
	}
}
