package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memoryAvatarStore struct {
	mu          sync.Mutex
	objects     map[string][]byte
	uploadErr   error
	downloadErr error
	deleteErr   error
	uploadCalls atomic.Int64
	readCalls   atomic.Int64
	deleteCalls atomic.Int64
}

func newMemoryAvatarStore() *memoryAvatarStore {
	return &memoryAvatarStore{
		objects: make(map[string][]byte),
	}
}

func (m *memoryAvatarStore) key(bucketID, fileID string) string {
	return bucketID + "/" + fileID
}

func (m *memoryAvatarStore) UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error) {
	m.uploadCalls.Add(1)
	raw, err := io.ReadAll(data)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploadErr != nil {
		return "", m.uploadErr
	}
	m.objects[m.key(bucketID, fileID)] = append([]byte(nil), raw...)
	return fileID, nil
}

func (m *memoryAvatarStore) DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error) {
	m.readCalls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.downloadErr != nil {
		return nil, m.downloadErr
	}
	data, ok := m.objects[m.key(bucketID, fileID)]
	if !ok {
		return nil, errors.New("supabase download error (status 404): not found")
	}
	return append([]byte(nil), data...), nil
}

func (m *memoryAvatarStore) DeleteArtifact(ctx context.Context, bucketID, fileID string) error {
	m.deleteCalls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleteErr != nil {
		return m.deleteErr
	}
	k := m.key(bucketID, fileID)
	if _, ok := m.objects[k]; !ok {
		return errors.New("supabase delete error (status 404): not found")
	}
	delete(m.objects, k)
	return nil
}

func TestFailoverAvatarStore_SupabaseQuotaFullFallsBackToNeonSmoothly(t *testing.T) {
	primary := newMemoryAvatarStore()
	fallback := newMemoryAvatarStore()

	// Seed v1 in primary before primary hits storage quota limit.
	v1PNG := []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
	if _, err := primary.UploadArtifact(context.Background(), "user-avatars", "u1.png", "avatar.png", bytes.NewReader(v1PNG)); err != nil {
		t.Fatalf("seed primary v1 failed: %v", err)
	}

	// Simulate Supabase storage full.
	primary.mu.Lock()
	primary.uploadErr = errors.New("supabase upload failed (status 507): storage quota exceeded")
	primary.mu.Unlock()

	store := NewFailoverAvatarStore(primary, fallback)
	v2PNG := []byte{0x89, 'P', 'N', 'G', 9, 9, 9}

	id, err := store.UploadArtifact(context.Background(), "user-avatars", "u1.png", "avatar.png", bytes.NewReader(v2PNG))
	if err != nil {
		t.Fatalf("expected smooth failover upload without error, got: %v", err)
	}
	if id != "u1.png" {
		t.Fatalf("unexpected file ID %q", id)
	}

	// Overwrite read must return v2 from fallback rather than stale v1.
	got, err := store.DownloadArtifact(context.Background(), "user-avatars", "u1.png")
	if err != nil {
		t.Fatalf("download after failover failed: %v", err)
	}
	if !bytes.Equal(got, v2PNG) {
		t.Fatalf("expected v2 PNG bytes %x, got %x", v2PNG, got)
	}

	// Subsequent upload while Supabase is in write cooldown skips primary completely.
	primaryUploadsBefore := primary.uploadCalls.Load()
	_, err = store.UploadArtifact(context.Background(), "user-avatars", "u2.png", "avatar.png", bytes.NewReader(v2PNG))
	if err != nil {
		t.Fatalf("cooldown upload failed: %v", err)
	}
	if primary.uploadCalls.Load() != primaryUploadsBefore {
		t.Fatalf("expected cooldown to skip failing primary writes; primary calls went from %d to %d", primaryUploadsBefore, primary.uploadCalls.Load())
	}

	// Reads still work when primary is missing the new key (404 -> fallback).
	got2, err := store.DownloadArtifact(context.Background(), "user-avatars", "u2.png")
	if err != nil || !bytes.Equal(got2, v2PNG) {
		t.Fatalf("expected fallback read for u2.png, got err=%v data=%x", err, got2)
	}

	// Delete must succeed even if object is missing in one of the stores.
	if err := store.DeleteArtifact(context.Background(), "user-avatars", "u2.png"); err != nil {
		t.Fatalf("expected idempotent delete across stores, got: %v", err)
	}
	if _, err := store.DownloadArtifact(context.Background(), "user-avatars", "u2.png"); err == nil {
		t.Fatalf("expected deleted object to be gone from both stores")
	}
}

func TestFailoverAvatarStore_ConcurrentHeavyLoad(t *testing.T) {
	primary := newMemoryAvatarStore()
	fallback := newMemoryAvatarStore()

	primary.uploadErr = errors.New("supabase upload error (status 503): service unavailable")
	primary.downloadErr = errors.New("supabase download error (status 503): connection refused")

	store := NewFailoverAvatarStore(primary, fallback)
	const workers = 40
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := []byte{0x89, 'P', 'N', 'G', byte(idx)}
			fileID := strings.Repeat("a", 4) + "_" + string(rune('a'+(idx%26))) + "_" + string(rune('0'+(idx%10))) + ".png"
			if _, err := store.UploadArtifact(context.Background(), "user-avatars", fileID, "avatar.png", bytes.NewReader(payload)); err != nil {
				errCh <- err
				return
			}
			got, err := store.DownloadArtifact(context.Background(), "user-avatars", fileID)
			if err != nil {
				errCh <- err
				return
			}
			if !bytes.Equal(got, payload) {
				errCh <- errors.New("payload mismatch during concurrent failover")
			}
		}(i)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent failover error: %v", err)
	}
}

func TestRawS3ObjectStore_RawBytesPreservedNoZstd(t *testing.T) {
	var mu sync.Mutex
	objects := make(map[string][]byte)
	var sawContentType string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[key] = body
			sawContentType = r.Header.Get("Content-Type")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			body, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case http.MethodDelete:
			mu.Lock()
			delete(objects, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	store, err := NewRawS3ObjectStore(S3Config{
		Endpoint:        srv.URL,
		Region:          "ap-southeast-1",
		Bucket:          "uploads",
		AccessKeyID:     "test-access",
		SecretAccessKey: "test-secret",
		ForcePathStyle:  true,
	})
	if err != nil {
		t.Fatalf("init raw s3 object store: %v", err)
	}

	rawPNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01, 0x02}
	if _, err := store.UploadArtifact(context.Background(), "user-avatars", "user1.png", "avatar.png", bytes.NewReader(rawPNG)); err != nil {
		t.Fatalf("raw upload failed: %v", err)
	}

	mu.Lock()
	stored := objects["uploads/user-avatars/user1.png"]
	ct := sawContentType
	mu.Unlock()

	if !bytes.Equal(stored, rawPNG) {
		t.Fatalf("expected raw PNG stored verbatim without zstd framing, got %x", stored)
	}
	if ct != "image/png" {
		t.Fatalf("expected Content-Type image/png, got %q", ct)
	}

	got, err := store.DownloadArtifact(context.Background(), "user-avatars", "user1.png")
	if err != nil || !bytes.Equal(got, rawPNG) {
		t.Fatalf("download failed: err=%v got=%x", err, got)
	}

	if err := store.DeleteArtifact(context.Background(), "user-avatars", "user1.png"); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if _, err := store.DownloadArtifact(context.Background(), "user-avatars", "user1.png"); err == nil {
		t.Fatalf("expected object removed after delete")
	}

	avatarOnly := BuildAvatarStorage(AvatarStorageConfig{
		SupabaseURL:                "https://example.supabase.co",
		SupabaseServiceKey:         "test-supabase-key",
		NeonStorageBucket:          "uploads",
		NeonStorageEndpoint:        "https://storage.ap-southeast-1.neon.tech",
		NeonStorageRegion:          "ap-southeast-1",
		NeonStorageAccessKeyID:     "neon-ak",
		NeonStorageSecretAccessKey: "neon-sk",
		NeonStorageUseCase:         "avatar_and_media_only",
	})
	fsStore, ok := avatarOnly.(*FailoverAvatarStore)
	if !ok {
		t.Fatalf("expected *FailoverAvatarStore for avatar_and_media_only, got %T", avatarOnly)
	}
	if _, ok := fsStore.primary.(*RawS3ObjectStore); !ok {
		t.Fatalf("expected Neon *RawS3ObjectStore as primary avatar store, got %T", fsStore.primary)
	}
	if _, ok := fsStore.fallback.(*SupabaseStorageDriver); !ok {
		t.Fatalf("expected *SupabaseStorageDriver as fallback avatar store, got %T", fsStore.fallback)
	}

	blocked := BuildAvatarStorage(AvatarStorageConfig{
		SupabaseURL:                "https://example.supabase.co",
		SupabaseServiceKey:         "test-supabase-key",
		NeonStorageBucket:          "uploads",
		NeonStorageEndpoint:        "https://storage.ap-southeast-1.neon.tech",
		NeonStorageRegion:          "ap-southeast-1",
		NeonStorageAccessKeyID:     "neon-ak",
		NeonStorageSecretAccessKey: "neon-sk",
		NeonStorageUseCase:         "artifacts_only",
	})
	if _, ok := blocked.(*SupabaseStorageDriver); !ok {
		t.Fatalf("expected fallback disabled when NeonStorageUseCase != avatar_and_media_only, got %T", blocked)
	}
}

func TestFailoverAvatarStore_DeleteIgnoresCooldownAndSurfacesSingleRailFailure(t *testing.T) {
	primary := newMemoryAvatarStore()
	fallback := newMemoryAvatarStore()
	store := NewFailoverAvatarStore(primary, fallback)

	// Force primary into write & read cooldown first
	store.recordPrimaryWriteFailure(errors.New("status 503 service unavailable"))
	if !store.shouldSkipPrimaryWrite() || !store.shouldSkipPrimaryRead() {
		t.Fatal("expected primary write & read cooldown active")
	}

	_, err := fallback.UploadArtifact(context.Background(), "user-avatars", "u-del.png", "a.png", bytes.NewReader([]byte("png")))
	if err != nil {
		t.Fatalf("seed fallback failed: %v", err)
	}

	// Primary failing delete must still attempt fallback AND return the primary error (never swallow partial failure)
	primary.deleteErr = errors.New("status 503 primary timeout")
	err = store.DeleteArtifact(context.Background(), "user-avatars", "u-del.png")
	if err == nil {
		t.Fatal("expected single-rail delete error to propagate instead of silent nil")
	}
	if primary.deleteCalls.Load() != 1 || fallback.deleteCalls.Load() != 1 {
		t.Fatalf("expected both primary (%d) and fallback (%d) delete calls despite cooldown",
			primary.deleteCalls.Load(), fallback.deleteCalls.Load())
	}
}

func TestFailoverAvatarStore_BoundedCacheAndTrackedCleanupDrain(t *testing.T) {
	primary := newMemoryAvatarStore()
	fallback := newMemoryAvatarStore()
	store := NewFailoverAvatarStore(primary, fallback)

	for i := 0; i < 64; i++ {
		store.markFallbackPreferred("bucket/" + string(rune('a'+(i%26))) + strings.Repeat("x", i%7))
	}
	if store.fallbackHints == nil || store.fallbackHints.Len() == 0 {
		t.Fatal("expected bounded fallbackHints cache populated")
	}

	// Trigger background delete cleanup by uploading to primary after seeding fallback.
	_, err := store.UploadArtifact(context.Background(), "user-avatars", "u-drain.png", "a.png", bytes.NewReader([]byte{0x89, 'P', 'N', 'G'}))
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := store.Close(ctx); err != nil {
		t.Fatalf("expected clean Close drain, got %v", err)
	}
}

func TestFailoverAvatarStore_OversizedPayloadRejected(t *testing.T) {
	primary := newMemoryAvatarStore()
	fallback := newMemoryAvatarStore()
	store := NewFailoverAvatarStore(primary, fallback)
	defer func() { _ = store.Close(context.Background()) }()

	oversized := io.LimitReader(&zeroReader{}, (50*1024*1024)+8)
	if _, err := store.UploadArtifact(context.Background(), "user-avatars", "huge.png", "huge.png", oversized); err == nil {
		t.Fatal("expected upload > 50 MiB to fail fast instead of OOMing")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}
