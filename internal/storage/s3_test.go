package storage

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

func TestS3StorageDriver_Follows302RedirectStrippingAuth(t *testing.T) {
	var cdnGotAuth string
	var cdnGotAmzDate string

	cdnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnGotAuth = r.Header.Get("Authorization")
		cdnGotAmzDate = r.Header.Get("X-Amz-Date")
		w.Header().Set("Content-Encoding", "zstd")
		enc, _ := zstd.NewWriter(nil)
		defer enc.Close()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(enc.EncodeAll([]byte("redirected-hf-payload"), nil))
	}))
	defer cdnServer.Close()

	gatewayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, cdnServer.URL+"/cas-bridge/blob", http.StatusFound)
			return
		}
		http.Error(w, "unexpected", http.StatusMethodNotAllowed)
	}))
	defer gatewayServer.Close()

	driver, err := NewS3StorageDriver(S3Config{
		Endpoint:        gatewayServer.URL,
		Region:          "us-east-1",
		Bucket:          "scandrix-artifacts",
		AccessKeyID:     "HFAK_TEST",
		SecretAccessKey: "secret",
		ForcePathStyle:  true,
	})
	if err != nil {
		t.Fatalf("NewS3StorageDriver: %v", err)
	}
	defer driver.Close()

	got, err := driver.DownloadArtifact(context.Background(), "review-artifacts", "obj-302")
	if err != nil {
		t.Fatalf("DownloadArtifact failed across 302 redirect: %v", err)
	}
	if string(got) != "redirected-hf-payload" {
		t.Fatalf("unexpected redirected payload: %q", string(got))
	}
	if cdnGotAuth != "" || cdnGotAmzDate != "" {
		t.Fatalf("expected cross-host redirect to strip Authorization and X-Amz-Date, got auth=%q amzDate=%q", cdnGotAuth, cdnGotAmzDate)
	}
}

func verifyLiveS3RoundTrip(t *testing.T, label string, cfg S3Config) {
	t.Helper()
	driver, err := NewS3StorageDriver(cfg)
	if err != nil {
		t.Fatalf("%s NewS3StorageDriver: %v", label, err)
	}
	defer driver.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := driver.EnsureBucket(ctx, cfg.Bucket); err != nil {
		t.Fatalf("%s EnsureBucket(%q): %v", label, cfg.Bucket, err)
	}

	probeID := "probe-" + uuid.New().String()
	payload := "ScanDrix live S3 zstd round-trip check (" + label + ")"
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, _ = driver.client.DeleteObject(cleanupCtx, &s3.DeleteObjectInput{
			Bucket: aws.String(cfg.Bucket),
			Key:    aws.String("review-artifacts/" + probeID),
		})
	})

	id, err := driver.UploadArtifact(ctx, "review-artifacts", probeID, "probe.txt", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("%s UploadArtifact: %v", label, err)
	}
	if id != probeID {
		t.Fatalf("%s expected id %q, got %q", label, probeID, id)
	}

	got, err := driver.DownloadArtifact(ctx, "review-artifacts", probeID)
	if err != nil {
		t.Fatalf("%s DownloadArtifact: %v", label, err)
	}
	if string(got) != payload {
		t.Fatalf("%s payload mismatch: got %q, want %q", label, string(got), payload)
	}
}

// TestS3StorageDriver_ConfiguredLive exercises real zstd upload, download, and cleanup
// against the configured primary S3 (Backblaze B2)
// and optional Supabase avatar bucket when SCANDRIX_STORAGE_LIVE_CHECK=true is set.
func TestS3StorageDriver_ConfiguredLive(t *testing.T) {
	if strings.TrimSpace(os.Getenv("SCANDRIX_STORAGE_LIVE_CHECK")) != "true" {
		t.Skip("SCANDRIX_STORAGE_LIVE_CHECK not set to true; skipping live S3 check")
	}

	bucket := strings.TrimSpace(os.Getenv("S3_BUCKET"))
	accessKey := strings.TrimSpace(os.Getenv("S3_ACCESS_KEY_ID"))
	secretKey := strings.TrimSpace(os.Getenv("S3_SECRET_ACCESS_KEY"))
	if bucket == "" || accessKey == "" || secretKey == "" {
		t.Fatal("S3_BUCKET, S3_ACCESS_KEY_ID, and S3_SECRET_ACCESS_KEY must be set when SCANDRIX_STORAGE_LIVE_CHECK=true")
	}

	t.Run("primary", func(t *testing.T) {
		endpoint := strings.TrimSpace(os.Getenv("S3_ENDPOINT"))
		verifyLiveS3RoundTrip(t, "primary", S3Config{
			Endpoint:        endpoint,
			Region:          strings.TrimSpace(os.Getenv("S3_REGION")),
			Bucket:          bucket,
			AccessKeyID:     accessKey,
			SecretAccessKey: secretKey,
			ForcePathStyle:  endpoint != "" || strings.EqualFold(os.Getenv("S3_FORCE_PATH_STYLE"), "true"),
		})
	})

	sbURL := strings.TrimSpace(os.Getenv("SUPABASE_URL"))
	sbKey := strings.TrimSpace(os.Getenv("SUPABASE_SERVICE_ROLE_KEY"))
	sbAvatarBucket := strings.TrimSpace(os.Getenv("SUPABASE_AVATAR_BUCKET"))
	if sbAvatarBucket == "" {
		sbAvatarBucket = "user-avatars"
	}
	if sbURL != "" && sbKey != "" {
		t.Run("supabase_avatars", func(t *testing.T) {
			drv := NewSupabaseStorageDriver(sbURL, sbKey)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			probeObj := "probe-" + uuid.New().String() + ".png"
			t.Cleanup(func() {
				cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cleanCancel()
				_ = drv.DeleteArtifact(cleanCtx, sbAvatarBucket, probeObj)
			})
			samplePNG := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
			if _, err := drv.UploadArtifact(ctx, sbAvatarBucket, probeObj, "avatar.png", bytes.NewReader(samplePNG)); err != nil {
				t.Fatalf("Supabase avatar UploadArtifact: %v", err)
			}
			got, err := drv.DownloadArtifact(ctx, sbAvatarBucket, probeObj)
			if err != nil {
				t.Fatalf("Supabase avatar DownloadArtifact: %v", err)
			}
			if !bytes.Equal(got, samplePNG) {
				t.Fatalf("Supabase avatar mismatch: got %d bytes, want %d", len(got), len(samplePNG))
			}
		})
	}
}
