package storage

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
)

func TestZstdCompressionRoundtrip(t *testing.T) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("failed creating zstd encoder: %v", err)
	}
	defer enc.Close()

	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatalf("failed creating zstd decoder: %v", err)
	}
	defer dec.Close()

	originalData := []byte("diff --git a/main.go b/main.go\nindex 1234567..89abcdef 100644\n--- a/main.go\n+++ b/main.go\n@@ -1,3 +1,3 @@\n-package old\n+package new\n")
	compressed := enc.EncodeAll(originalData, nil)

	if !isZstdCompressed(compressed) {
		t.Fatalf("expected compressed payload to have zstd magic header")
	}

	decompressed, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		t.Fatalf("failed decoding zstd: %v", err)
	}

	if !bytes.Equal(originalData, decompressed) {
		t.Fatalf("decompressed data does not match original")
	}
}

func TestS3StorageDriver_LocalStackLive(t *testing.T) {
	// Test against localstack if accessible
	driver, err := NewS3StorageDriver(S3Config{
		Endpoint:        "http://localhost:4566",
		Region:          "ap-south-1",
		Bucket:          "scandrix-artifacts",
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		ForcePathStyle:  true,
	})
	if err != nil {
		t.Fatalf("failed to create s3 storage driver: %v", err)
	}
	defer driver.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Ensure bucket exists
	if err := driver.EnsureBucket(ctx, "scandrix-artifacts"); err != nil {
		t.Skipf("skipping live localstack test (bucket unreachable): %v", err)
	}

	testFileID := "test-artifact-" + uuid.New().String()
	testContent := "package main\n\nfunc main() {\n\tprintln(\"Hello S3 zstd!\")\n}\n"

	// 1. Upload artifact with zstd compression
	uploadedID, err := driver.UploadArtifact(
		ctx,
		"review-diffs",
		testFileID,
		"main.go",
		strings.NewReader(testContent),
	)
	if err != nil {
		t.Fatalf("upload artifact failed: %v", err)
	}
	if uploadedID != testFileID {
		t.Fatalf("expected fileID %s, got %s", testFileID, uploadedID)
	}

	// 2. Download artifact and verify transparent decompression
	downloaded, err := driver.DownloadArtifact(ctx, "review-diffs", testFileID)
	if err != nil {
		t.Fatalf("download artifact failed: %v", err)
	}

	if string(downloaded) != testContent {
		t.Fatalf("downloaded content mismatch.\nExpected:\n%s\nGot:\n%s", testContent, string(downloaded))
	}
}

func TestS3StorageDriver_MockServer(t *testing.T) {
	var capturedEncoding string
	var capturedContentType string
	var capturedBody []byte

	enc, _ := zstd.NewWriter(nil)
	dec, _ := zstd.NewReader(nil)
	samplePayload := []byte("func TestASTNode() { return }")
	compressedSample := enc.EncodeAll(samplePayload, nil)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			capturedEncoding = r.Header.Get("Content-Encoding")
			capturedContentType = r.Header.Get("Content-Type")
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			capturedBody = buf.Bytes()
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Encoding", "zstd")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(compressedSample)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	driver, err := NewS3StorageDriver(S3Config{
		Endpoint:        ts.URL,
		Region:          "ap-south-1",
		Bucket:          "unit-test-bucket",
		AccessKeyID:     "fake-access-key",
		SecretAccessKey: "fake-secret-key",
		ForcePathStyle:  true,
	})
	if err != nil {
		t.Fatalf("init driver: %v", err)
	}
	defer driver.Close()

	ctx := context.Background()

	// 1. Upload verification
	fileID, err := driver.UploadArtifact(ctx, "unit-test-bucket", "file-123", "test.go", bytes.NewReader(samplePayload))
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	if fileID != "file-123" {
		t.Errorf("expected file-123, got %s", fileID)
	}
	if capturedEncoding != "zstd" {
		t.Errorf("expected Content-Encoding 'zstd', got %s", capturedEncoding)
	}
	if !strings.Contains(capturedContentType, "zstd") {
		t.Errorf("expected Content-Type application/zstd, got %s", capturedContentType)
	}
	if !isZstdCompressed(capturedBody) {
		t.Errorf("captured body was not zstd compressed")
	}

	// 2. Download verification
	downloaded, err := driver.DownloadArtifact(ctx, "unit-test-bucket", "file-123")
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if string(downloaded) != string(samplePayload) {
		t.Fatalf("expected payload %q, got %q", string(samplePayload), string(downloaded))
	}
	_ = dec
}
