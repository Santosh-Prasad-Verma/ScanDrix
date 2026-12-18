package previewdast

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/sandbox/contracts"
)

type fakeDualVMProvider struct {
	available   bool
	remote      bool
	createCount int
	onRun       func(role, cmd string) (string, error)
	files       map[string][]byte
}

func (f *fakeDualVMProvider) IsAvailable() bool         { return f.available }
func (f *fakeDualVMProvider) IsLoopbackReachable() bool { return !f.remote }
func (f *fakeDualVMProvider) CreateSandboxWithRepo(_ context.Context, params contracts.CreateSandboxParams) (contracts.SandboxInstance, error) {
	f.createCount++
	return &fakeDualVMInstance{
		id:    uuid.New(),
		role:  params.SandboxMetadata["role"],
		onRun: f.onRun,
		files: f.files,
	}, nil
}

type fakeDualVMInstance struct {
	id    uuid.UUID
	role  string
	onRun func(role, cmd string) (string, error)
	files map[string][]byte
}

func (f *fakeDualVMInstance) GetID() uuid.UUID                         { return f.id }
func (f *fakeDualVMInstance) GetTier() contracts.SandboxTier           { return contracts.TierMicroVM }
func (f *fakeDualVMInstance) GetRepoDir() string                       { return "/workspace" }
func (f *fakeDualVMInstance) GetBaseBranch() string                    { return "main" }
func (f *fakeDualVMInstance) RemoteCommands() contracts.RemoteCommands { return nil }
func (f *fakeDualVMInstance) ReadFile(rel string) ([]byte, error) {
	b, ok := f.files[rel]
	if !ok {
		return nil, errors.New("sandbox file not found")
	}
	return b, nil
}
func (f *fakeDualVMInstance) WriteFile(rel string, data []byte) error {
	f.files[rel] = data
	return nil
}
func (f *fakeDualVMInstance) Run(_ context.Context, cmd string, _ map[string]string, _ time.Duration) (*contracts.SandboxRunResult, error) {
	out := ""
	var err error
	if f.onRun != nil {
		out, err = f.onRun(f.role, cmd)
	}
	return &contracts.SandboxRunResult{Stdout: out, ExitCode: 0}, err
}
func (f *fakeDualVMInstance) Cleanup(_ context.Context) error { return nil }
func (f *fakeDualVMInstance) RunCommand(_ context.Context, _ contracts.CommandRequest) (*contracts.CommandResult, error) {
	return &contracts.CommandResult{ExitCode: 0}, nil
}
func (f *fakeDualVMInstance) Destroy(_ context.Context) error { return nil }

func TestDualVMOracleRunner_NeverTrustsExploitStdoutWithoutOracleConfirmation(t *testing.T) {
	oob, err := StartHTTPOOBReceiver()
	if err != nil {
		t.Fatalf("start OOB receiver: %v", err)
	}
	defer oob.Close()

	// Case 1: ExploitVM prints "PWNED!" in stdout, but external HTTP OOB receiver NEVER received callback -> MUST BE REFUTED
	prov := &fakeDualVMProvider{
		available: true,
		files:     map[string][]byte{},
		onRun: func(role, cmd string) (string, error) {
			return "EXPLOIT_CLAIMED_SUCCESS: PWNED!", nil
		},
	}
	runner := NewDualVMOracleRunner(prov, prov, oob)
	resRefuted, err := runner.Verify(context.Background(), OracleRequest{
		WorkspaceID:         uuid.New(),
		RepositoryID:        uuid.New(),
		FindingFingerprint:  "fp-ssrf-1",
		OracleKind:          OracleHTTPOOB,
		AssertionKey:        "tok-never-sent",
		ExploitCmd:          "curl fake",
		WorkspaceAuthorized: true,
	})
	if err != nil {
		t.Fatalf("verify refused failed: %v", err)
	}
	if resRefuted.Status != "refuted" {
		t.Fatalf("expected REFUTED when exploit agent lies without oracle signal, got %s (%s)", resRefuted.Status, resRefuted.Reason)
	}

	// Case 2: ExploitVM triggers real HTTP OOB hit -> MUST BE CONFIRMED with TargetVM & ExploitVM IDs recorded
	provLive := &fakeDualVMProvider{
		available: true,
		files:     map[string][]byte{},
		onRun: func(role, cmd string) (string, error) {
			if role == "effect_oracle_exploit_vm" {
				_, _ = http.Get(oob.BaseURL + "/oob/tok-real-hit")
			}
			return "done", nil
		},
	}
	runnerLive := NewDualVMOracleRunner(provLive, provLive, oob)
	resConfirmed, err := runnerLive.Verify(context.Background(), OracleRequest{
		WorkspaceID:         uuid.New(),
		RepositoryID:        uuid.New(),
		FindingFingerprint:  "fp-ssrf-1",
		OracleKind:          OracleHTTPOOB,
		AssertionKey:        "tok-real-hit",
		ExploitCmd:          "trigger oob",
		WorkspaceAuthorized: true,
	})
	if err != nil {
		t.Fatalf("verify confirmed failed: %v", err)
	}
	if resConfirmed.Status != "confirmed" || resConfirmed.TargetVMID == "" || resConfirmed.ExploitVMID == "" {
		t.Fatalf("expected CONFIRMED with target & exploit VM IDs, got %+v", resConfirmed)
	}
	if resConfirmed.TargetVMID == resConfirmed.ExploitVMID {
		t.Fatalf("expected separate TargetVM and ExploitVM instances")
	}
}

func TestDualVMOracleRunner_DBStateAuthEscalationAndAsyncDaemon(t *testing.T) {
	// Simulate TargetStartCmd running as a blocking HTTP daemon until daemonCtx is cancelled.
	prov := &fakeDualVMProvider{
		available: true,
		files:     map[string][]byte{},
		onRun: func(role, cmd string) (string, error) {
			switch cmd {
			case "./start-daemon":
				// Block slightly, verifying TargetStartCmd executes asynchronously while ExploitVM & Verifier proceed.
				time.Sleep(50 * time.Millisecond)
				return "listening", nil
			case "psql -c SELECT":
				return "EFFECT_OBSERVED=1", nil
			case "curl -s /admin":
				return "HTTP 403 forbidden", nil
			default:
				return "ok", nil
			}
		},
	}

	start := time.Now()
	dbRes, err := NewDualVMOracleRunner(prov, prov, SelectVerifier(OracleDBState, nil)).Verify(context.Background(), OracleRequest{
		WorkspaceID:         uuid.New(),
		RepositoryID:        uuid.New(),
		FindingFingerprint:  "fp-db-1",
		OracleKind:          OracleDBState,
		TargetStartCmd:      "./start-daemon",
		ExploitCmd:          "curl /inject",
		AssertionKey:        "psql -c SELECT",
		WorkspaceAuthorized: true,
	})
	if err != nil {
		t.Fatalf("db_state verify error: %v", err)
	}
	if dbRes.Status != "confirmed" {
		t.Fatalf("expected confirmed db_state verification, got %s (%s)", dbRes.Status, dbRes.Reason)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("expected async target daemon launch to finish fast, took %v", time.Since(start))
	}

	authRes, err := NewDualVMOracleRunner(prov, prov, SelectVerifier(OracleAuthEscalation, nil)).Verify(context.Background(), OracleRequest{
		WorkspaceID:         uuid.New(),
		RepositoryID:        uuid.New(),
		FindingFingerprint:  "fp-auth-1",
		OracleKind:          OracleAuthEscalation,
		ExploitCmd:          "curl /escalate",
		AssertionKey:        "curl -s /admin",
		WorkspaceAuthorized: true,
	})
	if err != nil {
		t.Fatalf("auth_escalation verify error: %v", err)
	}
	if authRes.Status != "refuted" {
		t.Fatalf("expected refuted auth_escalation when probe returns 403 forbidden, got %s (%s)", authRes.Status, authRes.Reason)
	}
}

func TestDualVMOracleRunner_FailsClosedOnMissingOrRemoteLoopbackOOB(t *testing.T) {
	// 1. SelectVerifier(OracleHTTPOOB, nil) must NEVER fall back to FileCanaryVerifier
	var typedNil *HTTPOOBReceiver
	v := SelectVerifier(OracleHTTPOOB, typedNil)
	if _, isFileCanary := v.(*FileCanaryVerifier); isFileCanary {
		t.Fatal("SelectVerifier(OracleHTTPOOB, nil) must never silently fall back to FileCanaryVerifier")
	}

	prov := &fakeDualVMProvider{available: true, remote: true, files: map[string][]byte{}}
	resNil, err := NewDualVMOracleRunner(prov, prov, v).Verify(context.Background(), OracleRequest{
		WorkspaceID:         uuid.New(),
		RepositoryID:        uuid.New(),
		FindingFingerprint:  "fp-nil-oob",
		OracleKind:          OracleHTTPOOB,
		WorkspaceAuthorized: true,
	})
	if err != nil {
		t.Fatalf("expected clean unavailable response, got err: %v", err)
	}
	if resNil.Status != "unavailable" || resNil.Reason != "http_oob_receiver_unavailable" {
		t.Fatalf("expected unavailable/http_oob_receiver_unavailable, got %+v", resNil)
	}
	if prov.createCount != 0 {
		t.Fatalf("expected 0 VMs provisioned when OOB verifier is unavailable, got %d", prov.createCount)
	}

	// 2. Remote provider + loopback HTTPOOBReceiver must report unavailable instead of injecting 127.0.0.1
	oob, err := StartHTTPOOBReceiver()
	if err != nil {
		t.Fatal(err)
	}
	defer oob.Close()

	resRemoteLoopback, err := NewDualVMOracleRunner(prov, prov, SelectVerifier(OracleHTTPOOB, oob)).Verify(context.Background(), OracleRequest{
		WorkspaceID:         uuid.New(),
		RepositoryID:        uuid.New(),
		FindingFingerprint:  "fp-remote-loopback",
		OracleKind:          OracleHTTPOOB,
		AssertionKey:        "tok-1",
		WorkspaceAuthorized: true,
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resRemoteLoopback.Status != "unavailable" || resRemoteLoopback.Reason != "remote_sandbox_oob_collector_unconfigured" {
		t.Fatalf("expected unavailable/remote_sandbox_oob_collector_unconfigured, got %+v", resRemoteLoopback)
	}
	if prov.createCount != 0 {
		t.Fatalf("expected 0 VMs provisioned for unreachable loopback collector, got %d", prov.createCount)
	}

	// 3. Remote provider + PublicOOBBroker works end-to-end when callback arrives at public collector
	broker := NewPublicOOBBroker(nil)
	wsID := uuid.New()
	repoID := uuid.New()
	pubVerif, err := broker.Issue(context.Background(), "https://api.scandrix.example", wsID, repoID, "ssrf-check", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	provPub := &fakeDualVMProvider{
		available: true,
		remote:    true,
		files:     map[string][]byte{},
		onRun: func(role, cmd string) (string, error) {
			if role == "effect_oracle_exploit_vm" {
				if matched := broker.RecordHit(context.Background(), pubVerif.token); !matched {
					t.Errorf("expected RecordHit for issued public token to match")
				}
			}
			return "ok", nil
		},
	}
	resPub, err := NewDualVMOracleRunner(provPub, provPub, SelectVerifier(OracleHTTPOOB, pubVerif)).Verify(context.Background(), OracleRequest{
		WorkspaceID:         wsID,
		RepositoryID:        repoID,
		FindingFingerprint:  "fp-remote-pub",
		OracleKind:          OracleHTTPOOB,
		ExploitCmd:          "curl $SCANDRIX_OOB_CALLBACK_URL",
		AssertionKey:        "ssrf-check",
		WorkspaceAuthorized: true,
	})
	if err != nil {
		t.Fatalf("public OOB verify failed: %v", err)
	}
	if resPub.Status != "confirmed" {
		t.Fatalf("expected confirmed public OOB proof, got %+v", resPub)
	}
}
