package failover_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/failover"
	"github.com/scandrix/backend/pkg/models"
)

type simProvider struct {
	name          string
	available     bool
	mu            sync.Mutex
	createErr     error
	failRunAfterN int // if > 0, fail every Run call once callCount >= failRunAfterN
	failRunErr    error
	createCalls   atomic.Int64
	activeCount   atomic.Int64
	instances     []*simInstance
}

func (p *simProvider) IsAvailable() bool {
	return p.available
}

func (p *simProvider) CreateSandboxWithRepo(ctx context.Context, params sandbox.CreateSandboxParams) (sandbox.SandboxInstance, error) {
	p.createCalls.Add(1)
	p.mu.Lock()
	err := p.createErr
	failAfter := p.failRunAfterN
	failErr := p.failRunErr
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	p.activeCount.Add(1)
	inst := &simInstance{
		id:            uuid.New(),
		provider:      p,
		repoDir:       "/workspace/" + p.name,
		baseBranch:    params.BaseBranch,
		files:         make(map[string][]byte),
		failRunAfterN: failAfter,
		failRunErr:    failErr,
	}
	p.mu.Lock()
	p.instances = append(p.instances, inst)
	p.mu.Unlock()
	return inst, nil
}

type simInstance struct {
	id            uuid.UUID
	provider      *simProvider
	repoDir       string
	baseBranch    string
	mu            sync.Mutex
	files         map[string][]byte
	commands      []string
	runCount      int
	failRunAfterN int
	failRunErr    error
	failWriteOnce atomic.Bool
	cleaned       atomic.Bool
}

func (s *simInstance) GetID() uuid.UUID             { return s.id }
func (s *simInstance) GetTier() sandbox.SandboxTier { return sandbox.TierMicroVM }
func (s *simInstance) GetRepoDir() string           { return s.repoDir }
func (s *simInstance) GetBaseBranch() string        { return s.baseBranch }
func (s *simInstance) RemoteCommands() sandbox.RemoteCommands {
	return sandbox.NewRemoteCommandAdapter(s.repoDir, s.Run, s.Run)
}

func (s *simInstance) WriteFile(relPath string, data []byte) error {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return err
	}
	if s.failWriteOnce.CompareAndSwap(true, false) {
		return sandbox.ClassifyHTTPResponse(s.provider.name, http.StatusServiceUnavailable, "disk write error")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[cleanRel] = append([]byte(nil), data...)
	return nil
}

func (s *simInstance) ReadFile(relPath string) ([]byte, error) {
	cleanRel, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[cleanRel]
	if !ok {
		return nil, fmt.Errorf("file %s not found", cleanRel)
	}
	return append([]byte(nil), b...), nil
}

func (s *simInstance) Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runCount++
	if s.failRunAfterN > 0 && s.runCount >= s.failRunAfterN {
		return nil, s.failRunErr
	}
	s.commands = append(s.commands, command)

	// Simulate predictable stateful command execution inside this isolated VM.
	if command == "return-exit-2" {
		return &sandbox.SandboxRunResult{ExitCode: 2, Stderr: "compile syntax error"}, nil
	}
	if strings.Contains(command, "CHECK_CONTEXT") {
		var sb strings.Builder
		sb.WriteString("provider=" + s.provider.name + "|")
		sb.WriteString("cmds=" + strings.Join(s.commands[:len(s.commands)-1], ",") + "|")
		for k, v := range s.files {
			sb.WriteString(k + "=" + string(v) + ";")
		}
		return &sandbox.SandboxRunResult{Stdout: sb.String(), ExitCode: 0}, nil
	}
	return &sandbox.SandboxRunResult{Stdout: "ok:" + s.provider.name, ExitCode: 0}, nil
}

func (s *simInstance) RunCommand(ctx context.Context, req sandbox.CommandRequest) (*sandbox.CommandResult, error) {
	return sandbox.NewRemoteCommandAdapter(s.repoDir, s.Run, s.Run).RunCommand(ctx, req)
}

func (s *simInstance) Cleanup(ctx context.Context) error {
	if s.cleaned.CompareAndSwap(false, true) {
		s.provider.activeCount.Add(-1)
	}
	return nil
}

func (s *simInstance) Destroy(ctx context.Context) error {
	return s.Cleanup(ctx)
}

func TestFailoverProvider_ExactOrderedChain(t *testing.T) {
	ctx := context.Background()
	params := sandbox.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
		Platform: models.ProviderGitHub,
	}

	e2bPrimary := &simProvider{name: "e2b-primary", available: true, createErr: sandbox.ClassifyHTTPResponse("e2b", 402, "quota exceeded")}
	e2bFallback := &simProvider{name: "e2b-fallback", available: true, createErr: sandbox.ClassifyHTTPResponse("e2b", 429, "rate limit")}
	vercelP := &simProvider{name: "vercel", available: true}

	fp := failover.NewFailoverProvider([]failover.ProviderSlot{
		{Name: "e2b-primary", Provider: e2bPrimary},
		{Name: "e2b-fallback", Provider: e2bFallback},
		{Name: "vercel", Provider: vercelP},
	}, failover.Options{})

	inst, err := fp.CreateSandboxWithRepo(ctx, params)
	if err != nil {
		t.Fatalf("expected failover to succeed on vercel tier, got: %v", err)
	}
	defer func() { _ = inst.Cleanup(ctx) }()

	ri := inst.(*failover.ResilientSandboxInstance)
	if ri.CurrentProviderName() != "vercel" {
		t.Fatalf("expected active provider 'vercel', got %q", ri.CurrentProviderName())
	}

	for _, p := range []*simProvider{e2bPrimary, e2bFallback, vercelP} {
		if p.createCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 creation call on %s in strict sequence, got %d", p.name, p.createCalls.Load())
		}
	}
}

func TestResilientSandboxInstance_MidSessionCrashPreservesContext(t *testing.T) {
	ctx := context.Background()
	params := sandbox.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "feat/context-keep",
		Platform: models.ProviderGitHub,
	}

	// e2b-primary creates cleanly, runs 1 command, then fails on the 2nd command.
	e2bPrimary := &simProvider{
		name:          "e2b-primary",
		available:     true,
		failRunAfterN: 2,
		failRunErr:    sandbox.ClassifyHTTPResponse("e2b", 503, "microvm unexpectedly terminated"),
	}
	// e2b-fallback is out of quota.
	e2bFallback := &simProvider{
		name:      "e2b-fallback",
		available: true,
		createErr: sandbox.ClassifyHTTPResponse("e2b", 402, "fallback quota depleted"),
	}
	// vercel picks up cleanly!
	vercelP := &simProvider{name: "vercel", available: true}

	fp := failover.NewFailoverProvider([]failover.ProviderSlot{
		{Name: "e2b-primary", Provider: e2bPrimary},
		{Name: "e2b-fallback", Provider: e2bFallback},
		{Name: "vercel", Provider: vercelP},
	}, failover.Options{})

	inst, err := fp.CreateSandboxWithRepo(ctx, params)
	if err != nil {
		t.Fatalf("CreateSandboxWithRepo failed: %v", err)
	}
	defer func() { _ = inst.Cleanup(ctx) }()

	// Step 1 on e2b-primary: setup command
	if _, err := inst.Run(ctx, "setup-step-1", nil, 10*time.Second); err != nil {
		t.Fatalf("setup command failed: %v", err)
	}
	// Step 2 on e2b-primary: write modified file
	if err := inst.WriteFile("pkg/handler.go", []byte("package pkg\nfunc Handle() int { return 42 }")); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	// Read-only grep on e2b-primary should NOT be replayed during failover.
	// Note: e2b-primary failRunAfterN is 2, so step 3 Run fails mid-session right here!
	res, err := inst.Run(ctx, "CHECK_CONTEXT", nil, 10*time.Second)
	if err != nil {
		t.Fatalf("expected transparent mid-session failover on crashed command, got err: %v", err)
	}

	if !strings.Contains(res.Stdout, "provider=vercel") {
		t.Fatalf("expected execution to resume on vercel, got stdout: %s", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "cmds=setup-step-1") {
		t.Fatalf("expected previous command context setup-step-1 to be replayed cleanly, got: %s", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "pkg/handler.go=package pkg\nfunc Handle() int { return 42 }") {
		t.Fatalf("expected previous WriteFile context to be restored cleanly, got: %s", res.Stdout)
	}

	// Also verify ReadFile works directly on the recovered vercel instance.
	gotFile, err := inst.ReadFile("pkg/handler.go")
	if err != nil || string(gotFile) != "package pkg\nfunc Handle() int { return 42 }" {
		t.Fatalf("ReadFile after failover mismatch: err=%v data=%q", err, string(gotFile))
	}

	// Verify old dead VM on e2b-primary was cleaned up asynchronously.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e2bPrimary.instances[0].cleaned.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !e2bPrimary.instances[0].cleaned.Load() {
		t.Fatalf("expected failed old e2b-primary instance to be cleaned up")
	}
}

func TestResilientSandboxInstance_NonZeroExitCodeDoesNotFailover(t *testing.T) {
	ctx := context.Background()
	p1 := &simProvider{name: "e2b-primary", available: true}
	p2 := &simProvider{name: "vercel", available: true}

	fp := failover.NewFailoverProvider([]failover.ProviderSlot{
		{Name: "e2b-primary", Provider: p1},
		{Name: "vercel", Provider: p2},
	}, failover.Options{})

	inst, err := fp.CreateSandboxWithRepo(ctx, sandbox.CreateSandboxParams{
		CloneURL: "https://github.com/acme/repo.git",
		Branch:   "main",
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	defer func() { _ = inst.Cleanup(ctx) }()

	res, err := inst.Run(ctx, "return-exit-2", nil, 10*time.Second)
	if err != nil {
		t.Fatalf("expected non-zero shell exit code to succeed cleanly without failover, got err: %v", err)
	}
	if res.ExitCode != 2 {
		t.Fatalf("expected exit code 2, got %d", res.ExitCode)
	}
	if p2.createCalls.Load() != 0 {
		t.Fatalf("expected zero failovers on normal shell exit code 2, got %d", p2.createCalls.Load())
	}
}

func TestFailoverProvider_HeavyConcurrentMultiUserLoad(t *testing.T) {
	ctx := context.Background()

	// Tier 1 crashes on 2nd Run, spilling & recovering seamlessly across tiers under 60 concurrent users.
	t1 := &simProvider{
		name:          "e2b-primary",
		available:     true,
		failRunAfterN: 2,
		failRunErr:    sandbox.ClassifyHTTPResponse("e2b", 429, "burst capacity hit"),
	}
	t2 := &simProvider{name: "e2b-fallback", available: true}
	t3 := &simProvider{name: "vercel", available: true}
	t4 := &simProvider{name: "pool-4", available: true}
	t5 := &simProvider{name: "pool-5", available: true}
	t6 := &simProvider{name: "pool-6", available: true}

	fp := failover.NewFailoverProvider([]failover.ProviderSlot{
		{Name: "e2b-primary", Provider: t1, SoftLimit: 3},
		{Name: "e2b-fallback", Provider: t2, SoftLimit: 4},
		{Name: "vercel", Provider: t3, SoftLimit: 4},
		{Name: "pool-4", Provider: t4, SoftLimit: 4},
		{Name: "pool-5", Provider: t5, SoftLimit: 4},
		{Name: "pool-6", Provider: t6, SoftLimit: 4},
	}, failover.Options{DefaultSoftLimit: 4})

	const concurrentUsers = 60
	var wg sync.WaitGroup
	errCh := make(chan error, concurrentUsers)

	for i := 0; i < concurrentUsers; i++ {
		wg.Add(1)
		go func(userIdx int) {
			defer wg.Done()
			inst, err := fp.CreateSandboxWithRepo(ctx, sandbox.CreateSandboxParams{
				CloneURL: "https://github.com/acme/repo.git",
				Branch:   "main",
			})
			if err != nil {
				errCh <- fmt.Errorf("user %d create failed: %w", userIdx, err)
				return
			}
			defer func() { _ = inst.Cleanup(ctx) }()

			marker := fmt.Sprintf("user-%d-ctx", userIdx)
			if _, err := inst.Run(ctx, "init-"+marker, nil, 5*time.Second); err != nil {
				errCh <- fmt.Errorf("user %d init failed: %w", userIdx, err)
				return
			}
			if err := inst.WriteFile("ctx.txt", []byte(marker)); err != nil {
				errCh <- fmt.Errorf("user %d write failed: %w", userIdx, err)
				return
			}
			res, err := inst.Run(ctx, "CHECK_CONTEXT", nil, 5*time.Second)
			if err != nil {
				errCh <- fmt.Errorf("user %d check failed: %w", userIdx, err)
				return
			}
			if !strings.Contains(res.Stdout, "ctx.txt="+marker) || !strings.Contains(res.Stdout, "init-"+marker) {
				errCh <- fmt.Errorf("user %d lost context during concurrency/failover: %s", userIdx, res.Stdout)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	// Soft limits should have spread concurrency cleanly beyond tier 1 & 2.
	if t2.createCalls.Load() == 0 {
		t.Fatalf("expected concurrent overflow + failover onto e2b-fallback")
	}

	// Ensure all active counts (including async cleanup of evicted old instances) drain cleanly to 0.
	deadline := time.Now().Add(2 * time.Second)
	for _, p := range []*simProvider{t1, t2, t3, t4, t5, t6} {
		for time.Now().Before(deadline) && p.activeCount.Load() != 0 {
			time.Sleep(10 * time.Millisecond)
		}
		if active := p.activeCount.Load(); active != 0 {
			t.Fatalf("expected activeCount == 0 on %s after cleanup, got %d", p.name, active)
		}
	}

	// Ensure invalid paths still rejected immediately without failover storm.
	sb, _ := fp.CreateSandboxWithRepo(ctx, sandbox.CreateSandboxParams{CloneURL: "https://github.com/acme/repo.git", Branch: "main"})
	if sb != nil {
		if err := sb.WriteFile("../../etc/passwd", []byte("x")); err == nil {
			t.Fatal("expected traversal rejection")
		}
		_ = sb.Cleanup(ctx)
	}
}
