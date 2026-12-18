package lease_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/lease"
	"github.com/scandrix/backend/internal/sandbox/null"
)

func TestLeaseManager_IsolatedPerJobLeases_NeverShared(t *testing.T) {
	ctx := context.Background()
	repo := lease.NewMemorySandboxLeaseRepository()
	nullProvider := null.NewNullSandboxProvider()

	mgr := lease.NewSandboxLeaseManager(nullProvider, repo, nil)

	orgID := uuid.New().String()
	prKey, err := contracts.BuildPrKey(orgID, "test-repo", 100)
	if err != nil {
		t.Fatalf("BuildPrKey failed: %v", err)
	}

	// 1. First caller allocates isolated sandbox
	res1, err := mgr.Acquire(ctx, prKey, "review", 30*time.Minute, nil)
	if err != nil {
		t.Fatalf("Acquire first failed: %v", err)
	}
	if !res1.WasCreated || res1.LeaseID == "" {
		t.Fatalf("expected WasCreated=true and non-empty leaseID, got %+v", res1)
	}

	// 2. Second caller passing the EXACT same prKey must NOT share or join sandbox 1
	res2, err := mgr.Acquire(ctx, prKey, "chat", 30*time.Minute, nil)
	if err != nil {
		t.Fatalf("Acquire second failed: %v", err)
	}
	if !res2.WasCreated {
		t.Error("expected res2.WasCreated = true; prKey must never be shared across jobs")
	}
	if res2.LeaseID == res1.LeaseID {
		t.Errorf("expected distinct leaseIDs, both got %s", res1.LeaseID)
	}

	// 3. Releasing first lease sets KillAt ONLY on first lease without affecting second lease
	if err := mgr.Release(ctx, res1.LeaseID, &contracts.ReleaseOptions{IdleTimeout: 10 * time.Second}); err != nil {
		t.Fatalf("Release res1 failed: %v", err)
	}
	doc1, _ := repo.FindByPrKey(ctx, prKey)
	if doc1 == nil || doc1.LeaseCount != 0 || doc1.KillAt == nil {
		t.Errorf("expected first lease decremented to 0 with KillAt scheduled, got %+v", doc1)
	}

	if err := mgr.Release(ctx, res2.LeaseID, &contracts.ReleaseOptions{IdleTimeout: 10 * time.Second}); err != nil {
		t.Fatalf("Release res2 failed: %v", err)
	}
}

func TestLeaseManager_LocalImmediateCleanup(t *testing.T) {
	ctx := context.Background()
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(nil, repo, nil)

	tmpDir := os.TempDir()
	localSandboxDir := filepath.Join(tmpDir, "scandrix-sandbox-cleanup-test")
	if err := os.MkdirAll(localSandboxDir, 0700); err != nil {
		t.Fatalf("failed creating local test dir: %v", err)
	}

	orgID := uuid.New().String()
	prKey, _ := contracts.BuildPrKey(orgID, "local-repo", 200)

	// Acquire isolated local sandbox record via UpsertAcquire -> UpdateReady
	res, err := mgr.Acquire(ctx, prKey, "review", 10*time.Minute, nil)
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	// Simulate local worktree path stored on the lease record before cleanup
	_ = repo.Delete(ctx, prKey)
	_, _ = repo.UpsertAcquire(ctx, prKey, 10*time.Minute, "review")
	_ = repo.UpdateReady(ctx, prKey, localSandboxDir)

	if err := mgr.Release(ctx, res.LeaseID, nil); err != nil {
		t.Fatalf("Release failed: %v", err)
	}

	if _, err := os.Stat(localSandboxDir); !os.IsNotExist(err) {
		t.Errorf("expected local sandbox dir %s to be deleted, but it still exists", localSandboxDir)
	}

	afterDoc, _ := repo.FindByPrKey(ctx, prKey)
	if afterDoc != nil {
		t.Errorf("expected lease doc to be deleted after local cleanup, got: %+v", afterDoc)
	}
}

func TestLeaseManager_MidCreateInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := lease.NewMemorySandboxLeaseRepository()

	orgID := uuid.New().String()
	prKey, _ := contracts.BuildPrKey(orgID, "mid-repo", 300)

	// Pre-invalidate
	_, _ = repo.UpsertAcquire(ctx, prKey, 10*time.Minute, "creator")
	_ = repo.MarkInvalidated(ctx, prKey)

	mgr := lease.NewSandboxLeaseManager(nil, repo, nil)

	// Acquiring on INVALIDATED doc should return SandboxInvalidatedError
	_, err := mgr.Acquire(ctx, prKey, "consumer", 10*time.Minute, nil)
	if err == nil {
		t.Fatal("expected SandboxInvalidatedError, got nil")
	}

	var invErr *contracts.SandboxInvalidatedError
	if !errors.As(err, &invErr) {
		t.Fatalf("expected *contracts.SandboxInvalidatedError, got: %T (%v)", err, err)
	}
}

func TestLeaseManager_BasePrKeyInvalidationMarksJobLeases(t *testing.T) {
	ctx := context.Background()
	repo := lease.NewMemorySandboxLeaseRepository()
	mgr := lease.NewSandboxLeaseManager(null.NewNullSandboxProvider(), repo, nil)

	orgID := uuid.New().String()
	baseKey, err := contracts.BuildPrKey(orgID, "repo-inv", 400)
	if err != nil {
		t.Fatalf("BuildPrKey: %v", err)
	}
	jobKey1, err := contracts.BuildJobPrKey(orgID, "repo-inv", 400, uuid.NewString())
	if err != nil {
		t.Fatalf("BuildJobPrKey: %v", err)
	}

	// Mark CREATING job lease directly via UpsertAcquire then invalidate by baseKey
	if _, err := repo.UpsertAcquire(ctx, jobKey1, 10*time.Minute, "review"); err != nil {
		t.Fatalf("UpsertAcquire jobKey1: %v", err)
	}
	if err := mgr.Invalidate(ctx, baseKey); err != nil {
		t.Fatalf("Invalidate baseKey: %v", err)
	}
	doc, err := repo.FindByPrKey(ctx, jobKey1)
	if err != nil || doc == nil || doc.State != lease.StateInvalidated {
		t.Fatalf("expected jobKey1 lease to be INVALIDATED via baseKey, got doc=%+v err=%v", doc, err)
	}
}
