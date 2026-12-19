package review

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/enclave"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/pkg/models"
)

type stubWorkspacePolicyReader struct {
	policy *database.WorkspaceSandboxPolicy
	err    error
}

func (s *stubWorkspacePolicyReader) GetWorkspaceSandboxPolicy(context.Context, uuid.UUID) (*database.WorkspaceSandboxPolicy, error) {
	return s.policy, s.err
}

type stubRepoROTokenReader struct {
	provider models.SCMProvider
	token    string
	scopes   string
	err      error
	calls    int
}

func (s *stubRepoROTokenReader) GetDecryptedRepoReadOnlyCloneToken(context.Context, uuid.UUID, uuid.UUID) (models.SCMProvider, string, string, error) {
	s.calls++
	return s.provider, s.token, s.scopes, s.err
}

type splitVMRecordingInstance struct {
	id         uuid.UUID
	externalID string
	stage      string
	cleaned    atomic.Bool
	runCount   atomic.Int32
	onRun      func(stage, cmd string)
	onCleanup  func(stage string)
}

func (s *splitVMRecordingInstance) GetID() uuid.UUID               { return s.id }
func (s *splitVMRecordingInstance) GetTier() contracts.SandboxTier { return contracts.TierMicroVM }
func (s *splitVMRecordingInstance) GetRepoDir() string             { return "/home/user/repo" }
func (s *splitVMRecordingInstance) GetBaseBranch() string          { return "main" }
func (s *splitVMRecordingInstance) ProviderName() string           { return "e2b" }
func (s *splitVMRecordingInstance) ExternalSandboxID() string      { return s.externalID }
func (s *splitVMRecordingInstance) RemoteCommands() contracts.RemoteCommands {
	return nil
}
func (s *splitVMRecordingInstance) Run(_ context.Context, cmd string, _ map[string]string, _ time.Duration) (*contracts.SandboxRunResult, error) {
	s.runCount.Add(1)
	if s.onRun != nil {
		s.onRun(s.stage, cmd)
	}
	return &contracts.SandboxRunResult{ExitCode: 0}, nil
}
func (s *splitVMRecordingInstance) ReadFile(string) ([]byte, error) { return nil, nil }
func (s *splitVMRecordingInstance) WriteFile(string, []byte) error  { return nil }
func (s *splitVMRecordingInstance) Cleanup(context.Context) error {
	s.cleaned.Store(true)
	if s.onCleanup != nil {
		s.onCleanup(s.stage)
	}
	return nil
}
func (s *splitVMRecordingInstance) Destroy(ctx context.Context) error {
	return s.Cleanup(ctx)
}
func (s *splitVMRecordingInstance) RunCommand(context.Context, contracts.CommandRequest) (*contracts.CommandResult, error) {
	return &contracts.CommandResult{}, nil
}

type splitVMEventsProvider struct {
	mu          sync.Mutex
	events      []string
	stages      []string
	vmByStage   map[string]*splitVMRecordingInstance
	opaqueBytes [][]byte
}

func (p *splitVMEventsProvider) IsAvailable() bool    { return true }
func (p *splitVMEventsProvider) ProviderName() string { return "e2b" }
func (p *splitVMEventsProvider) CreateSandboxWithRepo(_ context.Context, params contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.vmByStage == nil {
		p.vmByStage = make(map[string]*splitVMRecordingInstance)
	}
	stage := strings.TrimSpace(params.SandboxMetadata["stage"])
	if stage == "" {
		stage = "static"
	}
	p.stages = append(p.stages, stage)
	p.opaqueBytes = append(p.opaqueBytes, append([]byte(nil), params.OpaqueArchive...))
	p.events = append(p.events, "create:"+stage)

	if stage == "test" {
		if prev := p.vmByStage["static"]; prev != nil && !prev.cleaned.Load() {
			return nil, errors.New("P0-02 violation: VM-B created before VM-A destroyed")
		}
	}

	inst := &splitVMRecordingInstance{
		id:         uuid.New(),
		externalID: "sbx-" + stage,
		stage:      stage,
		onRun: func(st, _ string) {
			p.mu.Lock()
			p.events = append(p.events, "run:"+st)
			p.mu.Unlock()
		},
		onCleanup: func(st string) {
			p.mu.Lock()
			p.events = append(p.events, "destroy:"+st)
			p.mu.Unlock()
		},
	}
	p.vmByStage[stage] = inst
	return inst, nil
}

type noopSCMPublisher struct{}

func (noopSCMPublisher) SubmitPullRequestReview(context.Context, string, string, int, github.PullReviewSubmission) error {
	return nil
}
func (noopSCMPublisher) UpdateCheckRun(context.Context, string, string, int64, github.UpdateCheckRunRequest) error {
	return nil
}

func TestAcquireSandboxLease_ProdEnclaveFailClosedAndGLBBAllowlist(t *testing.T) {
	validSHA := strings.Repeat("c", 40)

	t.Run("production with unset CLONE_ENCLAVE_URL fails closed with 0 VM acquisitions", func(t *testing.T) {
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("APP_ENV", "production")

		leaseMgr := &captureLeaseManager{}
		orch := &Orchestrator{}
		orch.SetSandboxLeaseManager(leaseMgr)

		leaseID, inst, _ := orch.acquireSandboxLeaseForStage(context.Background(), ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/service",
			PullNumber:    7,
			HeadSHA:       validSHA,
		}, "static")

		if leaseID != "" || inst != nil || leaseMgr.acquireCalls != 0 {
			t.Fatalf("expected fail-closed diff-only when CLONE_ENCLAVE_URL unset in prod, got leaseID=%q calls=%d", leaseID, leaseMgr.acquireCalls)
		}
	})

	t.Run("workspace sandbox_paused kill switch blocks sandbox acquisition", func(t *testing.T) {
		enclaveHits := atomic.Int32{}
		enclaveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enclaveHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer enclaveSrv.Close()

		leaseMgr := &captureLeaseManager{}
		orch := &Orchestrator{}
		orch.SetSandboxLeaseManager(leaseMgr)
		orch.SetCloneEnclaveClient(enclave.NewClient(enclaveSrv.URL, "secret", enclaveSrv.Client()))
		orch.SetWorkspaceSandboxPolicyReader(&stubWorkspacePolicyReader{
			policy: &database.WorkspaceSandboxPolicy{SandboxPaused: true, SandboxPausedReason: "incident"},
		})

		leaseID, inst, _ := orch.acquireSandboxLeaseForStage(context.Background(), ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			Provider:      models.ProviderGitHub,
			RepoNamespace: "acme/service",
			PullNumber:    8,
			HeadSHA:       validSHA,
		}, "static")

		if leaseID != "" || inst != nil || leaseMgr.acquireCalls != 0 || enclaveHits.Load() != 0 {
			t.Fatalf("expected paused workspace to skip sandbox without enclave/Acquire calls")
		}
	})

	t.Run("GL/BB disabled by default unless workspace allowlisted AND uses per-repo RO token only", func(t *testing.T) {
		var receivedAuthToken string
		enclaveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req enclave.CloneRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			receivedAuthToken = req.AuthToken
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("X-ScanDrix-Resolved-SHA", validSHA)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02})
		}))
		defer enclaveSrv.Close()

		leaseMgr := &captureLeaseManager{}
		roReader := &stubRepoROTokenReader{provider: models.ProviderGitLab, token: "glpat-per-repo-ro-secret", scopes: "read_repository"}
		policyReader := &stubWorkspacePolicyReader{
			policy: &database.WorkspaceSandboxPolicy{GLBBSandboxEnabled: false},
		}

		orch := &Orchestrator{}
		orch.SetSandboxLeaseManager(leaseMgr)
		orch.SetCloneEnclaveClient(enclave.NewClient(enclaveSrv.URL, "secret", enclaveSrv.Client()))
		orch.SetWorkspaceSandboxPolicyReader(policyReader)
		orch.SetRepoCloneTokenReader(roReader)

		task := ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			Provider:      models.ProviderGitLab,
			RepoNamespace: "acme/payments",
			PullNumber:    15,
			HeadSHA:       validSHA,
			RawDiff:       "diff --git a/a.go b/a.go",
		}

		// 1. Not allowlisted -> skipped cleanly without reading repo RO token
		leaseID, _, _ := orch.acquireSandboxLeaseForStage(context.Background(), task, "static")
		if leaseID != "" || leaseMgr.acquireCalls != 0 || roReader.calls != 0 {
			t.Fatalf("expected GL/BB non-allowlisted workspace to skip sandbox without resolving RO token")
		}

		// 2. Allowlisted -> resolves per-repo RO token, provisions static stage with empty CloneURL/AuthToken
		policyReader.policy.GLBBSandboxEnabled = true
		leaseID, _, cloneParams := orch.acquireSandboxLeaseForStage(context.Background(), task, "static")
		if leaseID == "" || leaseMgr.acquireCalls != 1 || cloneParams == nil {
			t.Fatalf("expected GL sandbox acquired when allowlisted + per-repo RO token set")
		}
		if roReader.calls != 1 || receivedAuthToken != "glpat-per-repo-ro-secret" {
			t.Fatalf("expected enclave to receive per-repo RO token once, got calls=%d tok=%q", roReader.calls, receivedAuthToken)
		}
		if cloneParams.SandboxMetadata["stage"] != "static" || cloneParams.CloneURL != "" || cloneParams.AuthToken != "" {
			t.Fatalf("unexpected Stage/secret forwarding on CreateSandboxParams: %+v", cloneParams)
		}
	})
}

func TestOrchestrator_DestroysStaticVMBeforeBootingTestVMUnderSingleSlot(t *testing.T) {
	validSHA := strings.Repeat("d", 40)
	opaque := []byte{0x1f, 0x8b, 0x08, 0x00, 0xaa, 0xbb, 0xcc}

	enclaveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("X-ScanDrix-Resolved-SHA", validSHA)
		w.Header().Set("X-ScanDrix-File-Count", "1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(opaque)
	}))
	defer enclaveSrv.Close()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	prov := &splitVMEventsProvider{}
	leaseRepo := lease.NewMemorySandboxLeaseRepository()
	sem := lease.NewRedisSandboxSemaphore(rdb, lease.SemaphoreConfig{
		Plan:              "hobby",
		MaxGlobalSlots:    8,
		MaxWorkspaceSlots: 5,
		SlotTTL:           5 * time.Minute,
		Environment:       string(config.EnvStaging),
	})
	leaseMgr := lease.NewSandboxLeaseManager(prov, leaseRepo, nil)
	leaseMgr.SetSemaphore(sem)

	var mintCount, revokeCount atomic.Int32
	rotator := newTestTokenRotator(t, &mintCount, &revokeCount)

	catalog := rules.DefaultCatalog()
	evaluator, _ := rules.NewEvaluator(catalog)
	aiGateway := llm.NewGateway("", "", "", "")
	artifactClient := storage.NewDualRailStorage(nil, nil)

	orch := NewOrchestrator(nil, aiGateway, artifactClient, evaluator)
	orch.SetSCMPublisher(noopSCMPublisher{})
	orch.SetSandboxLeaseManager(leaseMgr)
	orch.SetTokenRotator(rotator)
	orch.SetCloneEnclaveClient(enclave.NewClient(enclaveSrv.URL, "test-enclave-secret", enclaveSrv.Client()))

	t.Run("destroys VM-A before booting VM-B while retaining 1 semaphore slot", func(t *testing.T) {
		prov.mu.Lock()
		prov.events = nil
		prov.stages = nil
		prov.vmByStage = nil
		prov.opaqueBytes = nil
		prov.mu.Unlock()

		sampleDiff := `diff --git a/payments.go b/payments.go
--- a/payments.go
+++ b/payments.go
@@ -1,3 +1,5 @@
 func ProcessPayment(userURL string) {
+	resp, err := http.Get(userURL)
+	_ = resp
+	_ = err
 }
`
		task := ExecutionTask{
			ReviewID:       uuid.New(),
			WorkspaceID:    uuid.New(),
			RepositoryID:   uuid.New(),
			Provider:       models.ProviderGitHub,
			RepoNamespace:  "acme/payments",
			PullNumber:     21,
			HeadSHA:        validSHA,
			InstallationID: 77,
			RawDiff:        sampleDiff,
		}
		_ = orch.ProcessReview(context.Background(), task)

		prov.mu.Lock()
		stages := append([]string(nil), prov.stages...)
		events := append([]string(nil), prov.events...)
		vmA := prov.vmByStage["static"]
		vmB := prov.vmByStage["test"]
		prov.mu.Unlock()

		if len(stages) != 2 || stages[0] != "static" || stages[1] != "test" {
			t.Fatalf("expected split static->test stages, got stages=%v events=%v", stages, events)
		}
		if vmA == nil || !vmA.cleaned.Load() {
			t.Fatalf("expected VM-A static sandbox to be destroyed, events=%v", events)
		}
		if vmB == nil || !vmB.cleaned.Load() {
			t.Fatalf("expected VM-B test sandbox to be destroyed on release, events=%v", events)
		}

		// Verify strict temporal order: destroy:static precedes create:test!
		destroyIdx, createBIdx := -1, -1
		for idx, ev := range events {
			if ev == "destroy:static" && destroyIdx == -1 {
				destroyIdx = idx
			}
			if ev == "create:test" && createBIdx == -1 {
				createBIdx = idx
			}
		}
		if destroyIdx == -1 || createBIdx == -1 || destroyIdx > createBIdx {
			t.Fatalf("expected destroy:static strictly before create:test, got events=%v", events)
		}

		// Verify semaphore slot was completely freed after lease release.
		var remCount int64
		for _, k := range mr.Keys() {
			if strings.Contains(k, ":global") || strings.Contains(k, ":ws:") {
				n, _ := rdb.ZCard(context.Background(), k).Result()
				remCount += n
			}
		}
		if remCount != 0 {
			t.Fatalf("expected 0 leaked Redis slots after split VM release, got remaining=%d keys=%v", remCount, mr.Keys())
		}
	})

	t.Run("skips VM-B entirely when 0 findings need remediation verification", func(t *testing.T) {
		prov.mu.Lock()
		prov.events = nil
		prov.stages = nil
		prov.vmByStage = nil
		prov.mu.Unlock()

		cleanDiff := `diff --git a/hello.txt b/hello.txt
--- a/hello.txt
+++ b/hello.txt
@@ -1 +1,2 @@
 hello
+world
`
		task := ExecutionTask{
			ReviewID:       uuid.New(),
			WorkspaceID:    uuid.New(),
			RepositoryID:   uuid.New(),
			Provider:       models.ProviderGitHub,
			RepoNamespace:  "acme/clean",
			PullNumber:     22,
			HeadSHA:        validSHA,
			InstallationID: 77,
			RawDiff:        cleanDiff,
		}
		_ = orch.ProcessReview(context.Background(), task)

		prov.mu.Lock()
		stages := append([]string(nil), prov.stages...)
		prov.mu.Unlock()

		if len(stages) != 1 || stages[0] != "static" {
			t.Fatalf("expected only VM-A (static) for clean diff with 0 verifications, got %v", stages)
		}
	})
}
