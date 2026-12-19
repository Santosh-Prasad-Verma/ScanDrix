package environments

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/sandbox/contracts"
)

type stubExecutor struct {
	restored []string
	cmds     []string
	snapSeq  int
}

func (s *stubExecutor) RestoreSnapshot(ctx context.Context, snapshotID string) error {
	s.restored = append(s.restored, snapshotID)
	return nil
}

func (s *stubExecutor) RunCommand(ctx context.Context, command string, env map[string]string) error {
	s.cmds = append(s.cmds, command)
	return nil
}

func (s *stubExecutor) CaptureSnapshot(ctx context.Context) (string, error) {
	s.snapSeq++
	return "snap-" + strconv.Itoa(s.snapSeq), nil
}

type memEnvStore struct {
	saved []EnvironmentSpec
}

func (m *memEnvStore) SaveSnapshotState(ctx context.Context, spec EnvironmentSpec) error {
	m.saved = append(m.saved, spec)
	return nil
}

func TestManager_SetupOnceThenFastRestoreAndMultiPortProbes(t *testing.T) {
	// Spin up an HTTP health server and raw TCP listener to verify concurrent multi-port readiness
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer httpSrv.Close()
	httpPort, _ := strconv.Atoi(strings.Split(httpSrv.URL, ":")[2])

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcpLn.Close() }()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	tcpPort := tcpLn.Addr().(*net.TCPAddr).Port

	store := &memEnvStore{}
	mgr := NewManager(store)

	spec := EnvironmentSpec{
		WorkspaceID:         uuid.New(),
		Name:                "api-dev",
		BaseBranch:          "main",
		SetupCommands:       []string{"npm ci", "npx prisma generate"},
		StartupCommands:     []string{"npm run dev &"},
		ReadinessTimeoutSec: 5,
		Ports: []PortProbe{
			{Name: "api-http", Host: "127.0.0.1", Port: httpPort, HTTPPath: "/healthz"},
			{Name: "worker-tcp", Host: "127.0.0.1", Port: tcpPort},
		},
	}

	// 1. Cold run executes SetupCommands and persists built snapshot
	coldExec := &stubExecutor{}
	res1, err := mgr.EnsureReady(context.Background(), spec, coldExec, map[string]string{"SCANDRIX_PROXY_HANDLE": "sdx_proxy_abc"})
	if err != nil {
		t.Fatalf("cold EnsureReady failed: %v", err)
	}
	if !res1.SetupRan || res1.RestoredFromSnapshot || res1.SnapshotID != "snap-1" || res1.ReadyPorts != 2 {
		t.Fatalf("unexpected cold EnsureReady result: %+v", res1)
	}
	if len(coldExec.cmds) != 3 { // 2 setup + 1 startup
		t.Fatalf("expected 3 commands on cold run, got %v", coldExec.cmds)
	}

	// 2. Subsequent run restores snapshot directly and skips heavy SetupCommands
	warmSpec := store.saved[len(store.saved)-1]
	warmExec := &stubExecutor{}
	res2, err := mgr.EnsureReady(context.Background(), warmSpec, warmExec, nil)
	if err != nil {
		t.Fatalf("warm EnsureReady failed: %v", err)
	}
	if res2.SetupRan || !res2.RestoredFromSnapshot || len(warmExec.restored) != 1 || warmExec.restored[0] != "snap-1" {
		t.Fatalf("expected fast snapshot restore skipping setup, got res=%+v exec=%+v", res2, warmExec)
	}
	if len(warmExec.cmds) != 1 || warmExec.cmds[0] != "npm run dev &" {
		t.Fatalf("expected only startup command on restored environment, got %v", warmExec.cmds)
	}
}

func TestWaitForPortsInSandbox_ValidationAndCommandExecution(t *testing.T) {
	invalidProbes := []PortProbe{
		{Name: "bad-port-0", Host: "127.0.0.1", Port: 0},
		{Name: "bad-port-hi", Host: "127.0.0.1", Port: 70000},
		{Name: "bad-host-inj", Host: "127.0.0.1;id", Port: 3000},
		{Name: "bad-host-flag", Host: "-evil", Port: 3000},
		{Name: "bad-path-space", Host: "127.0.0.1", Port: 3000, HTTPPath: "/health check"},
		{Name: "bad-path-quote", Host: "127.0.0.1", Port: 3000, HTTPPath: "/health'"},
	}
	for _, probe := range invalidProbes {
		err := WaitForPortsInSandbox(context.Background(), func(context.Context, string, map[string]string) error {
			t.Fatalf("runCmd should not be called for invalid probe %+v", probe)
			return nil
		}, []PortProbe{probe}, 5*time.Second)
		if err == nil {
			t.Errorf("expected validation error for probe %+v", probe)
		}
	}

	var capturedCmd string
	err := WaitForPortsInSandbox(context.Background(), func(_ context.Context, cmd string, _ map[string]string) error {
		capturedCmd = cmd
		return nil
	}, []PortProbe{
		{Name: "web", Port: 3000, HTTPPath: "healthz"},
		{Name: "db", Host: "127.0.0.1", Port: 5432},
	}, 15*time.Second)
	if err != nil {
		t.Fatalf("WaitForPortsInSandbox failed: %v", err)
	}
	for _, want := range []string{"http://127.0.0.1:3000/healthz", "/dev/tcp/127.0.0.1/5432", "SECONDS + 15"} {
		if !strings.Contains(capturedCmd, want) {
			t.Errorf("generated probe script missing %q:\n%s", want, capturedCmd)
		}
	}
}

type proberStubExecutor struct {
	stubExecutor
	restoreErr  error
	captureErr  error
	probedPorts []PortProbe
	probedTO    time.Duration
}

func (p *proberStubExecutor) RestoreSnapshot(ctx context.Context, snapshotID string) error {
	p.restored = append(p.restored, snapshotID)
	return p.restoreErr
}

func (p *proberStubExecutor) CaptureSnapshot(ctx context.Context) (string, error) {
	if p.captureErr != nil {
		return "", p.captureErr
	}
	return p.stubExecutor.CaptureSnapshot(ctx)
}

func (p *proberStubExecutor) ProbePortsInSandbox(_ context.Context, ports []PortProbe, timeout time.Duration) error {
	p.probedPorts = append([]PortProbe(nil), ports...)
	p.probedTO = timeout
	return nil
}

func TestManager_EnsureReady_PortProberAndSnapshotFallback(t *testing.T) {
	store := &memEnvStore{}
	mgr := NewManager(store)

	// 1. Cold build when CaptureSnapshot returns ErrSnapshotUnsupported falls back cleanly without error
	coldExec := &proberStubExecutor{captureErr: contracts.ErrSnapshotUnsupported}
	spec := EnvironmentSpec{
		WorkspaceID:         uuid.New(),
		Name:                "verify-app",
		BaseBranch:          "main",
		SetupCommands:       []string{"npm ci"},
		StartupCommands:     []string{"npm start &"},
		ReadinessTimeoutSec: 45,
		// Port 65432 is not listening on worker host, proving PortProber is used instead of host dial.
		Ports: []PortProbe{{Name: "app", Host: "127.0.0.1", Port: 65432, HTTPPath: "/"}},
	}
	res, err := mgr.EnsureReady(context.Background(), spec, coldExec, nil)
	if err != nil {
		t.Fatalf("expected cold EnsureReady with ErrSnapshotUnsupported to succeed, got %v", err)
	}
	if !res.SetupRan || res.RestoredFromSnapshot || res.SnapshotID != "" || res.ReadyPorts != 1 {
		t.Fatalf("unexpected cold fallback result: %+v", res)
	}
	if len(coldExec.probedPorts) != 1 || coldExec.probedTO != 45*time.Second {
		t.Fatalf("expected PortProber called with 1 port and 45s timeout, got ports=%v to=%v", coldExec.probedPorts, coldExec.probedTO)
	}
	if len(store.saved) == 0 || store.saved[len(store.saved)-1].SnapshotStatus != "pending" || store.saved[len(store.saved)-1].SnapshotID != "" {
		t.Fatalf("expected pending empty snapshot saved on unsupported fallback, got %+v", store.saved)
	}

	// 2. Warm restore when RestoreSnapshot returns ErrSnapshotNotFound falls back to Setup + Capture
	warmSpec := spec
	warmSpec.SnapshotID = "expired-snap"
	warmSpec.SnapshotStatus = "ready"
	warmSpec.SnapshotHash = ComputeSetupHash(spec.BaseBranch, spec.SetupCommands)
	warmExec := &proberStubExecutor{restoreErr: contracts.ErrSnapshotNotFound}
	res2, err := mgr.EnsureReady(context.Background(), warmSpec, warmExec, nil)
	if err != nil {
		t.Fatalf("expected warm EnsureReady fallback after ErrSnapshotNotFound to succeed, got %v", err)
	}
	if !res2.SetupRan || res2.RestoredFromSnapshot || res2.SnapshotID != "snap-1" {
		t.Fatalf("expected setup + fresh capture after expired snapshot, got %+v", res2)
	}
	if len(warmExec.cmds) != 2 {
		t.Fatalf("expected setup + startup commands to run after fallback, got %v", warmExec.cmds)
	}
}
