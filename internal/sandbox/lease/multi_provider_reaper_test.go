package lease_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/sandbox/vercel"
)

type stubRemoteInstance struct {
	id           uuid.UUID
	providerName string
	externalID   string
	repoDir      string
}

func (s *stubRemoteInstance) GetID() uuid.UUID                { return s.id }
func (s *stubRemoteInstance) GetTier() contracts.SandboxTier  { return contracts.TierMicroVM }
func (s *stubRemoteInstance) GetRepoDir() string              { return s.repoDir }
func (s *stubRemoteInstance) GetBaseBranch() string           { return "main" }
func (s *stubRemoteInstance) ProviderName() string            { return s.providerName }
func (s *stubRemoteInstance) ExternalSandboxID() string       { return s.externalID }
func (s *stubRemoteInstance) RemoteCommands() contracts.RemoteCommands {
	return nil
}
func (s *stubRemoteInstance) Run(context.Context, string, map[string]string, time.Duration) (*contracts.SandboxRunResult, error) {
	return &contracts.SandboxRunResult{}, nil
}
func (s *stubRemoteInstance) ReadFile(string) ([]byte, error)   { return nil, nil }
func (s *stubRemoteInstance) WriteFile(string, []byte) error  { return nil }
func (s *stubRemoteInstance) Cleanup(context.Context) error   { return nil }
func (s *stubRemoteInstance) Destroy(context.Context) error   { return nil }
func (s *stubRemoteInstance) RunCommand(context.Context, contracts.CommandRequest) (*contracts.CommandResult, error) {
	return &contracts.CommandResult{}, nil
}

type stubRemoteProvider struct {
	providerName string
	externalID   string
	mu           sync.Mutex
	destroyedIDs []string
}

func (p *stubRemoteProvider) IsAvailable() bool    { return true }
func (p *stubRemoteProvider) ProviderName() string { return p.providerName }
func (p *stubRemoteProvider) CreateSandboxWithRepo(context.Context, contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	return &stubRemoteInstance{
		id:           uuid.New(),
		providerName: p.providerName,
		externalID:   p.externalID,
		repoDir:      "/workspace/repo",
	}, nil
}
func (p *stubRemoteProvider) DestroyExternal(_ context.Context, externalID string) error {
	p.mu.Lock()
	p.destroyedIDs = append(p.destroyedIDs, externalID)
	p.mu.Unlock()
	return nil
}

func TestLeaseManager_PersistsProviderAndExternalIDAndReapsAfterRestart(t *testing.T) {
	ctx := context.Background()
	repo := lease.NewMemorySandboxLeaseRepository()

	provider := &stubRemoteProvider{
		providerName: "vercel",
		externalID:   "sess_vercel_12345",
	}
	mgr := lease.NewSandboxLeaseManager(provider, repo, nil)

	orgID := uuid.New().String()
	prKey, err := contracts.BuildPrKey(orgID, "multi-repo", 77)
	if err != nil {
		t.Fatalf("BuildPrKey failed: %v", err)
	}

	res, err := mgr.Acquire(ctx, prKey, "review", 10*time.Millisecond, &contracts.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if res.SandboxID != "sess_vercel_12345" {
		t.Fatalf("expected persisted remote SandboxID sess_vercel_12345 instead of /workspace/repo, got %q", res.SandboxID)
	}

	stored, err := repo.FindByPrKey(ctx, prKey)
	if err != nil || stored == nil {
		t.Fatalf("FindByPrKey failed: err=%v stored=%v", err, stored)
	}
	if stored.ProviderName != "vercel" || stored.ExternalSandboxID != "sess_vercel_12345" {
		t.Fatalf("expected persisted provider=vercel externalID=sess_vercel_12345, got provider=%q externalID=%q",
			stored.ProviderName, stored.ExternalSandboxID)
	}

	time.Sleep(20 * time.Millisecond)

	// Simulate worker restart: brand new reaper attaches single-provider hooks without in-memory instance map.
	reaper := lease.NewSandboxLeaseReaper(repo, nil)
	sandbox.AttachLeaseReaperHooks(reaper, provider)

	if err := reaper.ReapExpiredLeases(ctx); err != nil {
		t.Fatalf("ReapExpiredLeases failed: %v", err)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.destroyedIDs) != 1 || provider.destroyedIDs[0] != "sess_vercel_12345" {
		t.Fatalf("expected reaper to invoke vercel DestroyExternal with sess_vercel_12345, got %v", provider.destroyedIDs)
	}
}

func TestCloudProviders_DestroyExternalEndpoints(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var hits []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	e2bProv := e2b.NewE2BProvider(e2b.Config{APIKey: "e2b-key", Endpoint: srv.URL, HTTPClient: srv.Client()})
	vc := vercel.NewProvider(vercel.Config{Token: "vc-tok", Enabled: true, BaseURL: srv.URL, HTTPClient: srv.Client()})

	repo := lease.NewMemorySandboxLeaseRepository()
	reaper := lease.NewSandboxLeaseReaper(repo, nil)
	for _, d := range []contracts.RemoteSandboxDestroyer{e2bProv, vc} {
		reaper.RegisterProviderDestroyer(d.ProviderName(), d.DestroyExternal)
	}

	orgID := uuid.New().String()
	cases := []struct {
		prNum    int
		provider string
		extID    string
	}{
		{1, "vercel", "sess-1"},
		{2, "e2b", "sbx-2"},
	}
	for _, tc := range cases {
		pk, _ := contracts.BuildPrKey(orgID, "r", tc.prNum)
		_, _ = repo.UpsertAcquire(ctx, pk, -2*time.Minute, "review")
		_ = repo.UpdateReadyWithProvider(ctx, pk, tc.extID, tc.provider, tc.extID)
	}

	if err := reaper.ReapExpiredLeases(ctx); err != nil {
		t.Fatalf("ReapExpiredLeases failed: %v", err)
	}

	mu.Lock()
	joined := strings.Join(hits, "\n")
	mu.Unlock()
	for _, expected := range []string{
		"POST /v2/sandboxes/sessions/sess-1/stop",
		"DELETE /sandboxes/sbx-2",
	} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("expected reaper to hit %q; got:\n%s", expected, joined)
		}
	}
}
