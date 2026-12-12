package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

type mockDriver struct {
	uploadErr    error
	downloadErr  error
	uploadedID   string
	downloadRes  []byte
	calls        int
	uploadedBody []byte
}

func (m *mockDriver) UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error) {
	m.calls++
	if data != nil {
		m.uploadedBody, _ = io.ReadAll(data)
	}
	if m.uploadErr != nil {
		return "", m.uploadErr
	}
	return m.uploadedID, nil
}

func (m *mockDriver) DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error) {
	m.calls++
	if m.downloadErr != nil {
		return nil, m.downloadErr
	}
	return m.downloadRes, nil
}

func TestDualRailStorage_Upload_PrimarySuccess(t *testing.T) {
	primary := &mockDriver{uploadedID: "file-s3-123"}
	fallback := &mockDriver{uploadedID: "file-supabase-123"}

	dual := NewDualRailStorage(primary, fallback)

	data := bytes.NewReader([]byte("test diff content"))
	id, err := dual.UploadArtifact(context.Background(), "bucket-1", "file-123", "diff.patch", data)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if id != "file-s3-123" {
		t.Errorf("expected id 'file-s3-123', got %s", id)
	}
	if primary.calls != 1 {
		t.Errorf("expected primary calls == 1, got %d", primary.calls)
	}
	if fallback.calls != 0 {
		t.Errorf("expected fallback calls == 0, got %d", fallback.calls)
	}
}

func TestDualRailStorage_Upload_FallbackOnPrimaryFailure(t *testing.T) {
	primary := &mockDriver{uploadErr: errors.New("s3 403 quota exceeded")}
	fallback := &mockDriver{uploadedID: "file-supabase-456"}

	dual := NewDualRailStorage(primary, fallback)

	data := bytes.NewReader([]byte("test diff content"))
	id, err := dual.UploadArtifact(context.Background(), "bucket-1", "file-456", "diff.patch", data)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if id != "file-supabase-456" {
		t.Errorf("expected id 'file-supabase-456', got %s", id)
	}
	if primary.calls != 1 {
		t.Errorf("expected primary calls == 1, got %d", primary.calls)
	}
	if fallback.calls != 1 {
		t.Errorf("expected fallback calls == 1, got %d", fallback.calls)
	}
	if string(fallback.uploadedBody) != "test diff content" {
		t.Errorf("expected fallback to receive full payload after primary consumed stream, got %q", string(fallback.uploadedBody))
	}
}

func TestDualRailStorage_Download_Fallback(t *testing.T) {
	primary := &mockDriver{downloadErr: errors.New("s3 timeout")}
	fallback := &mockDriver{downloadRes: []byte("diff data from supabase")}

	dual := NewDualRailStorage(primary, fallback)

	res, err := dual.DownloadArtifact(context.Background(), "bucket-1", "file-789")
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if string(res) != "diff data from supabase" {
		t.Errorf("unexpected content: %s", string(res))
	}
}

func TestBuildS3Storage(t *testing.T) {
	store, err := BuildS3Storage(S3Config{
		Endpoint:        "https://s3.us-east-005.backblazeb2.com",
		Region:          "us-east-005",
		Bucket:          "scandrix-artifacts",
		AccessKeyID:     "primary-key",
		SecretAccessKey: "primary-secret",
		ForcePathStyle:  true,
	})
	if err != nil {
		t.Fatalf("BuildS3Storage failed: %v", err)
	}
	if store.Primary == nil || store.Fallback != nil {
		t.Fatalf("expected primary Backblaze S3 driver wired and no fallback, got primary=%v fallback=%v", store.Primary != nil, store.Fallback != nil)
	}

	emptyStore, err := BuildS3Storage(S3Config{})
	if err != nil {
		t.Fatalf("BuildS3Storage empty failed: %v", err)
	}
	if emptyStore.Primary != nil || emptyStore.Fallback != nil {
		t.Fatalf("expected empty store when bucket is unset, got primary=%v fallback=%v", emptyStore.Primary != nil, emptyStore.Fallback != nil)
	}
}

type mockDeleterDriver struct {
	mockDriver
	deleteErr   error
	deleteCalls int
}

func (m *mockDeleterDriver) DeleteArtifact(ctx context.Context, bucketID, fileID string) error {
	m.deleteCalls++
	return m.deleteErr
}

func TestDualRailStorage_DeleteArtifactAttemptsBothRailsUnconditionally(t *testing.T) {
	primary := &mockDeleterDriver{deleteErr: errors.New("primary s3 unavailable")}
	fallback := &mockDeleterDriver{}

	dual := NewDualRailStorage(primary, fallback)
	err := dual.DeleteArtifact(context.Background(), "review-artifacts", "art-123")
	if err == nil {
		t.Fatalf("expected primary error to surface via joined error")
	}
	if primary.deleteCalls != 1 {
		t.Fatalf("expected primary delete called once, got %d", primary.deleteCalls)
	}
	if fallback.deleteCalls != 1 {
		t.Fatalf("expected fallback delete attempted even when primary failed, got %d", fallback.deleteCalls)
	}

	// 404 Not Found on both rails succeeds idempotently
	primary.deleteErr = errors.New("NoSuchKey: not found (status 404)")
	fallback.deleteErr = errors.New("http 404 not found")
	if err := dual.DeleteArtifact(context.Background(), "review-artifacts", "art-123"); err != nil {
		t.Fatalf("expected idempotent 404 delete to return nil, got %v", err)
	}
}
