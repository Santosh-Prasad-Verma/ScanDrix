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
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/e2b"
	"github.com/scandrix/backend/internal/sandbox/instabox"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/sandbox/sandscale"
	"github.com/scandrix/backend/internal/sandbox/vercel"
)

type stubRemoteInstance struct {
	id           uuid.UUID
	providerName string
	externalID   string
	repoDir      string
}

func (s *stubRemoteInstance) GetID() uuid.UUID               { return s.id }
func (s *stubRemoteInstance) GetTier() contracts.SandboxTier { return contracts.TierMicroVM }
func (s *stubRemoteInstance) GetRepoDir() string             { return s.repoDir }
func (s *stubRemoteInstance) GetBaseBranch() string          { return "main" }
func (s *stubRemoteInstance) ProviderName() string           { return s.providerName }
func (s *stubRemoteInstance) ExternalSandboxID() string      { return s.externalID }
func (s *stubRemoteInstance) RemoteCommands() contracts.RemoteCommands {
	return nil
}
func (s *stubRemoteInstance) Run(context.Context, string, map[string]string, time.Duration) (*contracts.SandboxRunResult, error) {
	return &contracts.SandboxRunResult{}, nil
}
func (s *stubRemoteInstance) ReadFile(string) ([]byte, error) { return nil, nil }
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
	t.Setenv("APP_ENV", "development")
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
	ib := instabox.NewProvider(instabox.Config{APIKey: "ibk-tok", BaseURL: srv.URL, HTTPClient: srv.Client()})
	sc := sandscale.NewProvider(sandscale.Config{APIKey: "nia-tok", BaseURL: srv.URL, HTTPClient: srv.Client()})

	repo := lease.NewMemorySandboxLeaseRepository()
	reaper := lease.NewSandboxLeaseReaper(repo, nil)
	for _, d := range []contracts.RemoteSandboxDestroyer{e2bProv, vc, ib, sc} {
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
		{3, "instabox", "m_3"},
		{4, "sandscale", "inst-4"},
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
		"DELETE /v1/machines/m_3",
		"DELETE /api/v1/sandbox/instances/inst-4",
	} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("expected reaper to hit %q; got:\n%s", expected, joined)
		}
	}
}

func TestReapOrphanedListedSandboxes_ReapsInstaboxAndSandscaleByEnv(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	ctx := context.Background()
	var mu sync.Mutex
	var deletedPaths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/machines":
			_, _ = w.Write([]byte(`{"machines":[
				{"id":"m_orphan","state":"running","createdAt":"2020-01-01T00:00:00Z","metadata":{"env":"staging"}},
				{"id":"m_paused","state":"suspended","createdAt":"2026-12-18T16:59:00Z","metadata":{"env":"staging"}}
			],"nextCursor":null}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sandbox/instances":
			_, _ = w.Write([]byte(`{"data":[
				{"id":"sbx_orphan","status":"running","started_at":"2020-01-01T00:00:00Z","metadata":{"env":"staging"}},
				{"id":"sbx_other_env","status":"running","started_at":"2020-01-01T00:00:00Z","metadata":{"env":"production"}}
			],"has_more":false}`))
		case r.Method == http.MethodDelete:
			mu.Lock()
			deletedPaths = append(deletedPaths, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{Environment: config.EnvStaging}
	reaper := lease.NewSandboxLeaseReaper(nil, cfg)
	reaper.SetOrphanGrace(10 * time.Second)

	ib := instabox.NewProvider(instabox.Config{APIKey: "ibk_1", BaseURL: srv.URL, HTTPClient: srv.Client()})
	sc := sandscale.NewProvider(sandscale.Config{APIKey: "nia_1", BaseURL: srv.URL, HTTPClient: srv.Client()})
	for _, d := range []contracts.RemoteSandboxDestroyer{ib, sc} {
		reaper.RegisterProviderDestroyer(d.ProviderName(), d.DestroyExternal)
	}
	reaper.RegisterProviderLister(ib)
	reaper.RegisterProviderLister(sc)

	if err := reaper.ReapOrphanedListedSandboxes(ctx); err != nil {
		t.Fatalf("ReapOrphanedListedSandboxes failed: %v", err)
	}

	mu.Lock()
	joined := strings.Join(deletedPaths, "\n")
	mu.Unlock()
	for _, want := range []string{"/v1/machines/m_orphan", "/v1/machines/m_paused", "/api/v1/sandbox/instances/sbx_orphan"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %s reaped, got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "sbx_other_env") {
		t.Fatalf("must NEVER reap sibling environment sandbox, got:\n%s", joined)
	}
}
