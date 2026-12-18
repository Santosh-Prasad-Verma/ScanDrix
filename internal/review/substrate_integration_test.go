package review

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/verifier"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/environments"
	"github.com/scandrix/backend/internal/sandbox/proxy"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

func TestOrchestrator_CredentialProxyScrubsGitToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	broker := proxy.NewCredentialBroker(nil)
	proxyBase, err := broker.Start("127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = broker.Close() }()

	o := NewOrchestrator(nil, nil, nil, nil)
	o.SetCredentialBroker(broker)

	params := contracts.CreateSandboxParams{
		CloneURL:  "https://github.com/acme/repo.git",
		AuthToken: "ghs_secret_token_should_not_enter_vm",
		Platform:  models.ProviderGitHub,
	}
	handle := o.attachCredentialProxyGrant(ExecutionTask{
		ReviewID:    uuid.New(),
		WorkspaceID: uuid.New(),
		Provider:    models.ProviderGitHub,
	}, &params)
	require.NotEmpty(t, handle)
	require.Empty(t, params.AuthToken)
	require.Equal(t, handle, params.SandboxMetadata["SCANDRIX_PROXY_HANDLE"])
	require.Equal(t, proxyBase+"/git", params.SandboxMetadata["SCANDRIX_GIT_PROXY_URL"])

	// Handle works against host broker until explicitly revoked
	broker.RevokeHandle(handle)
	req, _ := http.NewRequest(http.MethodPost, proxyBase+"/llm/test", nil)
	req.Header.Set("Authorization", "Bearer "+handle)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestPRReviewV2Stores_LiveNeonRoundtrip(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to exercise Wave 2 stores against live PostgreSQL")
	}

	ctx := context.Background()
	client, err := database.NewClient(ctx, dsn)
	require.NoError(t, err)
	defer client.Close()

	wsID := uuid.New()
	defer func() {
		_ = client.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM public.workspaces WHERE id = $1`, wsID)
			return nil
		})
	}()
	require.NoError(t, client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.workspaces (id, name, slug) VALUES ($1, 'Store Live Test', $2)`, wsID, "store-live-"+wsID.String()[:8])
		return err
	}))

	// 1. Living Walkthrough Store upsert + optimistic version increment
	wtStore := NewPostgresWalkthroughStore(client)
	rec1, err := wtStore.UpsertWalkthroughDocument(ctx, WalkthroughDocumentRecord{
		WorkspaceID:    wsID,
		RepoNamespace:  "acme/live",
		PullNumber:     101,
		HeadSHA:        "sha1",
		MarkdownBody:   "## v1",
		CheckboxStates: map[string]bool{"review_inline_findings": true},
		MermaidValid:   true,
	})
	require.NoError(t, err)
	require.Equal(t, 1, rec1.Version)
	loadedWT, err := wtStore.GetWalkthroughDocument(ctx, wsID, "acme/live", 101)
	require.NoError(t, err)
	require.NotNil(t, loadedWT)
	require.True(t, loadedWT.CheckboxStates["review_inline_findings"])

	// 2. Tracked Findings Store track + fixed
	tfStore := commands.NewPostgresTrackedFindingsStore(client)
	_, err = tfStore.UpsertTracked(ctx, commands.TrackedFindingRecord{
		WorkspaceID:        wsID,
		RepoNamespace:      "acme/live",
		PullNumber:         101,
		FindingFingerprint: "fp-live-1",
		Status:             "tracked",
		TrackedBy:          "tarun",
	})
	require.NoError(t, err)
	fixed, err := tfStore.MarkFixed(ctx, wsID, "acme/live", 101, "fp-live-1", "tarun")
	require.NoError(t, err)
	require.Equal(t, "fixed", fixed.Status)

	// 3. Slop Store roundtrip
	slopStore := NewPostgresSlopStore(client)
	savedSlop, err := slopStore.SaveAssessment(ctx, SlopAssessment{
		WorkspaceID:    wsID,
		RepoNamespace:  "acme/live",
		PullNumber:     101,
		HeadSHA:        "sha1",
		AuthorUsername: "contributor",
		SlopDetected:   false,
	})
	require.NoError(t, err)
	require.Equal(t, "contributor", savedSlop.AuthorUsername)

	// 4. Custom Check Overrides Store roundtrip
	ovStore := gates.NewPostgresCheckOverrideStore(client)
	require.NoError(t, ovStore.UpsertOverride(ctx, gates.CustomCheckOverride{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/live",
		PullNumber:    101,
		CheckName:     "SOC2",
		Reason:        "Approved exception",
		Actor:         "tarun",
	}))
	ovs, err := ovStore.ListOverrides(ctx, wsID, "acme/live", 101)
	require.NoError(t, err)
	require.Contains(t, ovs, "soc2")

	// 5. Merge Risk & 5-Gate Approval Store roundtrip
	mrStore := NewPostgresMergeRiskApprovalStore(client)
	risk, err := EvaluateMergeRisk(ctx, MergeRiskInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/live",
		PullNumber:    101,
		HeadSHA:       "sha1",
		ChangedFiles:  []string{"README.md"},
	}, MergeRiskPolicyConfig{Enabled: true, AutoApproveEnabled: true}, nil, mrStore)
	require.NoError(t, err)
	app, err := EvaluateAutoApproval5Gates(ctx, MergeRiskInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/live",
		PullNumber:    101,
		HeadSHA:       "sha1",
	}, MergeRiskPolicyConfig{Enabled: true, AutoApproveEnabled: true}, risk, mrStore)
	require.NoError(t, err)
	require.Equal(t, ActionWithheld, app.Action)

	// 6. Selective Formal Verifier Store roundtrip
	fv := verifier.NewFormalVerifier(verifier.NewPostgresFormalVerificationStore(client), nil, 0)
	run, err := fv.VerifyStage(ctx, wsID, uuid.New(), "acme/live", 101, "sha1", nil, nil)
	require.NoError(t, err)
	require.Equal(t, verifier.FormalSkipped, run.Status)
}

type stubBasicSandbox struct {
	id          uuid.UUID
	lastTimeout time.Duration
	lastCmd     string
}

func (s *stubBasicSandbox) GetID() uuid.UUID                         { return s.id }
func (s *stubBasicSandbox) GetTier() contracts.SandboxTier           { return contracts.TierWorktree }
func (s *stubBasicSandbox) GetRepoDir() string                       { return "/tmp/repo" }
func (s *stubBasicSandbox) GetBaseBranch() string                    { return "main" }
func (s *stubBasicSandbox) RemoteCommands() contracts.RemoteCommands { return nil }
func (s *stubBasicSandbox) ReadFile(string) ([]byte, error)          { return nil, nil }
func (s *stubBasicSandbox) WriteFile(string, []byte) error           { return nil }
func (s *stubBasicSandbox) Cleanup(context.Context) error            { return nil }
func (s *stubBasicSandbox) Destroy(context.Context) error            { return nil }
func (s *stubBasicSandbox) RunCommand(context.Context, contracts.CommandRequest) (*contracts.CommandResult, error) {
	return &contracts.CommandResult{}, nil
}
func (s *stubBasicSandbox) Run(_ context.Context, cmd string, _ map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	s.lastCmd = cmd
	s.lastTimeout = timeout
	return &contracts.SandboxRunResult{ExitCode: 0}, nil
}

type stubSnapshotSandbox struct {
	stubBasicSandbox
	capturedID string
	restoredID string
}

func (s *stubSnapshotSandbox) CaptureSnapshot(context.Context) (string, error) {
	return s.capturedID, nil
}
func (s *stubSnapshotSandbox) RestoreSnapshot(_ context.Context, id string) error {
	s.restoredID = id
	return nil
}

func TestSandboxEnvExecutor_SnapshotDelegationAndInSandboxPortProbe(t *testing.T) {
	basic := &stubBasicSandbox{id: uuid.New()}
	execBasic := &sandboxEnvExecutor{sbx: basic}

	// Non-snapshot sandbox must return ErrSnapshotUnsupported (never a synthetic "snap-..." ID)
	_, err := execBasic.CaptureSnapshot(context.Background())
	require.ErrorIs(t, err, contracts.ErrSnapshotUnsupported)
	err = execBasic.RestoreSnapshot(context.Background(), "snap-123")
	require.ErrorIs(t, err, contracts.ErrSnapshotUnsupported)

	// ProbePortsInSandbox passes timeout+5s to sbx.Run (beyond 90s RunCommand cap)
	err = execBasic.ProbePortsInSandbox(context.Background(), []environments.PortProbe{
		{Name: "web", Host: "127.0.0.1", Port: 3000, HTTPPath: "/health"},
	}, 120*time.Second)
	require.NoError(t, err)
	require.Equal(t, 125*time.Second, basic.lastTimeout)
	require.Contains(t, basic.lastCmd, "http://127.0.0.1:3000/health")

	// Snapshot-capable sandbox delegates real capture & restore
	snapSbx := &stubSnapshotSandbox{
		stubBasicSandbox: stubBasicSandbox{id: uuid.New()},
		capturedID:       "e2b-paused-vm-1",
	}
	execSnap := &sandboxEnvExecutor{sbx: snapSbx}
	gotID, err := execSnap.CaptureSnapshot(context.Background())
	require.NoError(t, err)
	require.Equal(t, "e2b-paused-vm-1", gotID)
	require.NoError(t, execSnap.RestoreSnapshot(context.Background(), "e2b-paused-vm-1"))
	require.Equal(t, "e2b-paused-vm-1", snapSbx.restoredID)
}
