package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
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
	fallback := &mockDriver{uploadedID: "file-fallback-123"}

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
	fallback := &mockDriver{uploadedID: "file-fallback-456"}

	dual := NewDualRailStorage(primary, fallback)

	data := bytes.NewReader([]byte("test diff content"))
	id, err := dual.UploadArtifact(context.Background(), "bucket-1", "file-456", "diff.patch", data)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if id != "file-fallback-456" {
		t.Errorf("expected id 'file-fallback-456', got %s", id)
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
	fallback := &mockDriver{downloadRes: []byte("diff data from fallback")}

	dual := NewDualRailStorage(primary, fallback)

	res, err := dual.DownloadArtifact(context.Background(), "bucket-1", "file-789")
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	if string(res) != "diff data from fallback" {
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

type mockRawDriver struct {
	mockDriver
	putErr       error
	presignErr   error
	presignedURL string
	lastKey      string
	lastCT       string
	lastKMS      string
	lastBody     []byte
	putCalls     int
	presignCalls int
}

func (m *mockRawDriver) PutRawObject(ctx context.Context, key, contentType string, body io.Reader, size int64, kmsKeyID string) error {
	m.putCalls++
	m.lastKey = key
	m.lastCT = contentType
	m.lastKMS = kmsKeyID
	if body != nil {
		m.lastBody, _ = io.ReadAll(body)
	}
	return m.putErr
}

func (m *mockRawDriver) PresignGetObject(ctx context.Context, key string, ttl time.Duration) (string, error) {
	m.presignCalls++
	m.lastKey = key
	if m.presignErr != nil {
		return "", m.presignErr
	}
	return m.presignedURL, nil
}

func TestDualRailStorage_RawMediaDelegationAndSeekableFallback(t *testing.T) {
	// Unsupported when neither driver implements RawMediaStorage
	unsupportedDual := NewDualRailStorage(&mockDriver{}, nil)
	if err := unsupportedDual.PutRawObject(context.Background(), "k", "video/mp4", strings.NewReader("x"), 1, ""); err == nil {
		t.Fatal("expected error when neither driver implements RawMediaStorage")
	}
	if _, err := unsupportedDual.PresignGetObject(context.Background(), "k", 5*time.Minute); err == nil {
		t.Fatal("expected error when neither driver implements RawMediaStorage")
	}

	// Primary failure with seekable reader rewinds and succeeds on fallback
	primary := &mockRawDriver{putErr: errors.New("primary unavailable"), presignErr: errors.New("presign unavailable")}
	fallback := &mockRawDriver{presignedURL: "https://fallback.example/signed?X-Amz-Expires=300"}
	dual := NewDualRailStorage(primary, fallback)

	payload := []byte("raw-mp4-stream")
	if err := dual.PutRawObject(context.Background(), "verify/run/full.mp4", "video/mp4", bytes.NewReader(payload), int64(len(payload)), "kms-1"); err != nil {
		t.Fatalf("PutRawObject fallback failed: %v", err)
	}
	if primary.putCalls != 1 || fallback.putCalls != 1 {
		t.Fatalf("expected 1 primary call and 1 fallback call, got primary=%d fallback=%d", primary.putCalls, fallback.putCalls)
	}
	if !bytes.Equal(fallback.lastBody, payload) || fallback.lastKMS != "kms-1" {
		t.Fatalf("expected rewound payload and KMS key on fallback, got body=%q kms=%q", fallback.lastBody, fallback.lastKMS)
	}

	urlStr, err := dual.PresignGetObject(context.Background(), "verify/run/full.mp4", 5*time.Minute)
	if err != nil || urlStr != "https://fallback.example/signed?X-Amz-Expires=300" {
		t.Fatalf("unexpected PresignGetObject result: url=%q err=%v", urlStr, err)
	}
}
