package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/stretchr/testify/assert"
)

type spyLifecycleArtifactDeleter struct {
	calls []string
	fail  string
}

func (s *spyLifecycleArtifactDeleter) DeleteArtifact(_ context.Context, bucketID, fileID string) error {
	key := bucketID + "/" + fileID
	s.calls = append(s.calls, key)
	if s.fail != "" && fileID == s.fail {
		return errors.New("simulated transient s3 failure")
	}
	return nil
}

type spyLifecycleLeaseManager struct {
	invalidated []string
	failKey     string
}

func (s *spyLifecycleLeaseManager) Acquire(_ context.Context, _, _ string, _ time.Duration, _ *contracts.CreateSandboxParams) (*contracts.AcquireResult, error) {
	return nil, nil
}

func (s *spyLifecycleLeaseManager) Release(_ context.Context, _ string, _ *contracts.ReleaseOptions) error {
	return nil
}

func (s *spyLifecycleLeaseManager) Invalidate(_ context.Context, prKey string) error {
	s.invalidated = append(s.invalidated, prKey)
	if s.failKey != "" && prKey == s.failKey {
		return errors.New("simulated lease store error")
	}
	return nil
}

func TestExecuteLifecyclePurgeEffects_DeletesArtifactsAndInvalidatesSandboxLeases(t *testing.T) {
	artSpy := &spyLifecycleArtifactDeleter{fail: "art-err"}
	leaseSpy := &spyLifecycleLeaseManager{failKey: "ws/acme/repo#1"}

	purgeRes := &database.RepositoryPurgeResult{
		WorkspaceID:      uuid.New(),
		ArtifactKeys:     []string{"art-err", "diffs/pr-42.diff", "art-2"},
		SandboxLeaseKeys: []string{"ws/acme/repo#1", "ws/acme/repo#2"},
	}

	executeLifecyclePurgeEffects(context.Background(), purgeRes, artSpy, leaseSpy)

	assert.Equal(t, []string{
		"review-artifacts/art-err",
		"review-artifacts/diffs/pr-42.diff",
		"review-artifacts/art-2",
	}, artSpy.calls)
	assert.Equal(t, []string{
		"ws/acme/repo#1",
		"ws/acme/repo#2",
	}, leaseSpy.invalidated)
}

func TestExecuteLifecyclePurgeEffects_NilSafe(t *testing.T) {
	assert.NotPanics(t, func() {
		executeLifecyclePurgeEffects(context.Background(), nil, nil, nil)
		executeLifecyclePurgeEffects(context.Background(), &database.RepositoryPurgeResult{
			ArtifactKeys:     []string{"k1"},
			SandboxLeaseKeys: []string{"pr-1"},
		}, nil, nil)
	})
}
