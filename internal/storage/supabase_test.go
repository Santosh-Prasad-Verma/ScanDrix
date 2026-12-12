package storage

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSupabaseStorageDriver_UploadAndDownload(t *testing.T) {
	storedFiles := make(map[string][]byte)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/storage/v1/bucket" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"message":"bucket created"}`))
			return
		}

		if r.Method == http.MethodPost {
			// Upload object
			buf := new(bytes.Buffer)
			buf.ReadFrom(r.Body)
			storedFiles[r.URL.Path] = buf.Bytes()
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"Key":"uploaded"}`))
			return
		}

		if r.Method == http.MethodGet {
			// Download object
			data, ok := storedFiles[r.URL.Path]
			if !ok {
				// try mapping authenticated path to upload path
				uploadPath := bytes.Replace([]byte(r.URL.Path), []byte("/storage/v1/object/authenticated/"), []byte("/storage/v1/object/"), 1)
				data, ok = storedFiles[string(uploadPath)]
			}
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			w.Write(data)
			return
		}

		http.Error(w, "unsupported method", http.StatusBadRequest)
	}))
	defer ts.Close()

	driver := NewSupabaseStorageDriver(ts.URL, "test-key")

	ctx := context.Background()
	payload := []byte("diff --git a/main.go b/main.go\n+package main")

	// 1. Upload
	uploadedID, err := driver.UploadArtifact(ctx, "test-bucket", "artifacts/diff-01.patch", "diff.patch", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("unexpected upload error: %v", err)
	}
	if uploadedID != "artifacts/diff-01.patch" {
		t.Errorf("expected uploadedID 'artifacts/diff-01.patch', got %q", uploadedID)
	}

	// 2. Download
	downloaded, err := driver.DownloadArtifact(ctx, "test-bucket", "artifacts/diff-01.patch")
	if err != nil {
		t.Fatalf("unexpected download error: %v", err)
	}
	if string(downloaded) != string(payload) {
		t.Errorf("expected downloaded content %q, got %q", string(payload), string(downloaded))
	}
}

func TestSupabaseStorageDriver_AutoEnsureBucketOn404(t *testing.T) {
	bucketCreated := false
	uploadAttempts := 0

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/storage/v1/bucket" {
			bucketCreated = true
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"id":"auto-bucket"}`))
			return
		}

		if r.Method == http.MethodPost {
			uploadAttempts++
			if !bucketCreated {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"statusCode":"404","error":"Bucket not found","message":"Bucket not found"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"Key":"auto-bucket/file.txt"}`))
			return
		}
	}))
	defer ts.Close()

	driver := NewSupabaseStorageDriver(ts.URL, "test-key")
	ctx := context.Background()

	id, err := driver.UploadArtifact(ctx, "auto-bucket", "file.txt", "file.txt", bytes.NewReader([]byte("auto content")))
	if err != nil {
		t.Fatalf("expected successful upload after auto-bucket creation, got: %v", err)
	}
	if id != "file.txt" {
		t.Errorf("expected id 'file.txt', got %q", id)
	}
	if !bucketCreated {
		t.Errorf("expected bucket to be automatically created")
	}
	if uploadAttempts != 2 {
		t.Errorf("expected 2 upload attempts (1 failed with 404, 1 succeeded), got %d", uploadAttempts)
	}
}

func TestSupabaseStorageDriver_AutoEnsureBucketOn400NoSuchBucket(t *testing.T) {
	bucketCreated := false
	uploadAttempts := 0

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/storage/v1/bucket" {
			bucketCreated = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"review-artifacts"}`))
			return
		}

		if r.Method == http.MethodPost {
			uploadAttempts++
			if !bucketCreated {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"statusCode":"404","error":"Bucket not found","message":"Bucket not found","code":"NoSuchBucket"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Key":"review-artifacts/pr-1.diff"}`))
			return
		}
	}))
	defer ts.Close()

	driver := NewSupabaseStorageDriver(ts.URL, "test-key")
	id, err := driver.UploadArtifact(context.Background(), "review-artifacts", "pr-1.diff", "pr-1.diff", bytes.NewReader([]byte("diff")))
	if err != nil {
		t.Fatalf("expected successful upload after HTTP 400 NoSuchBucket auto-create, got: %v", err)
	}
	if id != "pr-1.diff" {
		t.Errorf("expected id 'pr-1.diff', got %q", id)
	}
	if !bucketCreated || uploadAttempts != 2 {
		t.Errorf("expected bucket auto-creation and retry (created=%v, attempts=%d)", bucketCreated, uploadAttempts)
	}
}

func TestSupabaseStorageDriver_PNGUploadAndDelete(t *testing.T) {
	storedFiles := make(map[string][]byte)
	var seenUploadCT string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/storage/v1/object/user-avatars/"):
			seenUploadCT = r.Header.Get("Content-Type")
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(r.Body)
			storedFiles[r.URL.Path] = buf.Bytes()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Key":"user-avatars/u.png"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/storage/v1/object/user-avatars/"):
			objPath := r.URL.Path
			if _, ok := storedFiles[objPath]; !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"not_found"}`))
				return
			}
			delete(storedFiles, objPath)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"message":"deleted"}`))
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	driver := NewSupabaseStorageDriver(ts.URL, "test-key")
	ctx := context.Background()
	_, err := driver.UploadArtifact(ctx, "user-avatars", "uid-1.png", "avatar.png", bytes.NewReader([]byte("pngdata")))
	if err != nil {
		t.Fatalf("UploadArtifact failed: %v", err)
	}
	if seenUploadCT != "image/png" {
		t.Fatalf("expected Content-Type image/png for png avatar, got %q", seenUploadCT)
	}
	if err := driver.DeleteArtifact(ctx, "user-avatars", "uid-1.png"); err != nil {
		t.Fatalf("DeleteArtifact failed: %v", err)
	}
	// Second delete returns 404 from server and must succeed idempotently.
	if err := driver.DeleteArtifact(ctx, "user-avatars", "uid-1.png"); err != nil {
		t.Fatalf("expected idempotent 404 DeleteArtifact to succeed, got %v", err)
	}
}
