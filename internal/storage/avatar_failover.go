package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/netguard"
)

const (
	defaultAvatarWriteCooldown  = 2 * time.Minute
	defaultAvatarOutageCooldown = 30 * time.Second
	maxFallbackHintEntries      = 10000
)

// AvatarObjectStore matches controllers.AvatarObjectStore so primary Supabase Storage and
// Neon Object Storage fallback can be swapped transparently without changing handlers.
type AvatarObjectStore interface {
	UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error)
	DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error)
	DeleteArtifact(ctx context.Context, bucketID, fileID string) error
}

// RawS3ObjectStore stores uncompressed media/avatar objects in an S3-compatible bucket
// such as Neon Object Storage ("uploads"). Unlike S3StorageDriver, it writes raw image
// bytes without zstd framing so avatar responses can be served verbatim.
type RawS3ObjectStore struct {
	client        *s3.Client
	defaultBucket string
	region        string

	bucketMu    sync.Mutex
	bucketReady map[string]bool
}

// NewRawS3ObjectStore initializes a raw S3-compatible object store (e.g. Neon Object Storage).
func NewRawS3ObjectStore(cfg S3Config) (*RawS3ObjectStore, error) {
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, errors.New("raw s3 object store bucket cannot be empty")
	}
	client, region := newS3Client(cfg)
	return &RawS3ObjectStore{
		client:        client,
		defaultBucket: strings.TrimSpace(cfg.Bucket),
		region:        region,
		bucketReady:   make(map[string]bool),
	}, nil
}

func (s *RawS3ObjectStore) resolveTarget(bucketID, fileID string) (string, string, error) {
	targetBucket := s.defaultBucket
	targetKey := strings.TrimLeft(strings.TrimSpace(fileID), "/")
	cleanBucket := strings.Trim(strings.TrimSpace(bucketID), "/")
	if targetBucket == "" {
		targetBucket = cleanBucket
	} else if cleanBucket != "" && cleanBucket != targetBucket {
		targetKey = cleanBucket + "/" + targetKey
	}
	if targetBucket == "" {
		return "", "", errors.New("avatar storage target bucket cannot be empty")
	}
	if targetKey == "" {
		return "", "", errors.New("avatar storage target key cannot be empty")
	}
	return targetBucket, targetKey, nil
}

func (s *RawS3ObjectStore) ensureBucket(ctx context.Context, targetBucket string) error {
	s.bucketMu.Lock()
	if s.bucketReady[targetBucket] {
		s.bucketMu.Unlock()
		return nil
	}
	s.bucketMu.Unlock()

	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(targetBucket)})
	if err == nil {
		s.bucketMu.Lock()
		s.bucketReady[targetBucket] = true
		s.bucketMu.Unlock()
		return nil
	}

	createInput := &s3.CreateBucketInput{Bucket: aws.String(targetBucket)}
	if s.region != "" && s.region != "us-east-1" {
		createInput.CreateBucketConfiguration = &types.CreateBucketConfiguration{
			LocationConstraint: types.BucketLocationConstraint(s.region),
		}
	}
	_, createErr := s.client.CreateBucket(ctx, createInput)
	if createErr != nil {
		var alreadyExists *types.BucketAlreadyExists
		var alreadyOwned *types.BucketAlreadyOwnedByYou
		msg := createErr.Error()
		if !errors.As(createErr, &alreadyExists) && !errors.As(createErr, &alreadyOwned) &&
			!strings.Contains(msg, "BucketAlreadyExists") && !strings.Contains(msg, "BucketAlreadyOwnedByYou") {
			return fmt.Errorf("create avatar bucket %s: %w", targetBucket, createErr)
		}
	}

	s.bucketMu.Lock()
	s.bucketReady[targetBucket] = true
	s.bucketMu.Unlock()
	return nil
}

// UploadArtifact uploads raw image bytes directly without zstd compression.
func (s *RawS3ObjectStore) UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error) {
	targetBucket, targetKey, err := s.resolveTarget(bucketID, fileID)
	if err != nil {
		return "", err
	}
	rawBytes, err := netguard.ReadBodyBounded(data, netguard.DefaultMaxArtifactBytes)
	if err != nil {
		return "", fmt.Errorf("read avatar bytes: %w", err)
	}
	if err := s.ensureBucket(ctx, targetBucket); err != nil {
		// Continue and let PutObject report if bucket is pre-provisioned with write-only permissions.
		slog.Debug("Avatar bucket ensure warning", "bucket", targetBucket, "error", err)
	}

	contentType := http.DetectContentType(rawBytes)
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(filename)), ".png") {
		contentType = "image/png"
	}

	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(targetBucket),
		Key:         aws.String(targetKey),
		Body:        bytes.NewReader(rawBytes),
		ContentType: aws.String(contentType),
		Metadata: map[string]string{
			"original-filename": filename,
			"uploaded-at":       time.Now().UTC().Format(time.RFC3339),
		},
	})
	if err != nil {
		return "", fmt.Errorf("raw s3 put object (%s/%s): %w", targetBucket, targetKey, err)
	}
	return fileID, nil
}

// DownloadArtifact retrieves raw bytes from the target object or bare fileID key.
func (s *RawS3ObjectStore) DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error) {
	targetBucket, targetKey, err := s.resolveTarget(bucketID, fileID)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(targetBucket),
		Key:    aws.String(targetKey),
	})
	if err != nil && targetKey != fileID {
		if fallbackResp, fallbackErr := s.client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(targetBucket),
			Key:    aws.String(strings.TrimLeft(fileID, "/")),
		}); fallbackErr == nil {
			resp = fallbackResp
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("raw s3 get object (%s/%s): %w", targetBucket, targetKey, err)
	}
	defer resp.Body.Close()
	return netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxArtifactBytes)
}

// DeleteArtifact deletes an avatar object idempotently, ignoring 404/NoSuchKey errors.
func (s *RawS3ObjectStore) DeleteArtifact(ctx context.Context, bucketID, fileID string) error {
	targetBucket, targetKey, err := s.resolveTarget(bucketID, fileID)
	if err != nil {
		return err
	}
	keys := []string{targetKey}
	bare := strings.TrimLeft(strings.TrimSpace(fileID), "/")
	if bare != "" && bare != targetKey {
		keys = append(keys, bare)
	}
	for _, k := range keys {
		_, delErr := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(targetBucket),
			Key:    aws.String(k),
		})
		if delErr != nil && !isStorageNotFoundError(delErr) {
			return fmt.Errorf("raw s3 delete object (%s/%s): %w", targetBucket, k, delErr)
		}
	}
	return nil
}

// FailoverAvatarStore writes user avatars to Supabase Storage primarily and fails over
// seamlessly to Neon Object Storage ("uploads" bucket) whenever Supabase Storage is full,
// rate-limited, degraded, or unreachable — without failing the user request or crashing.
type FailoverAvatarStore struct {
	primary        AvatarObjectStore
	fallback       AvatarObjectStore
	writeCooldown  time.Duration
	outageCooldown time.Duration
	nowFn          func() time.Time

	mu                 sync.RWMutex
	primaryWriteDownTo time.Time
	primaryReadDownTo  time.Time
	fallbackHints      *limiter.BoundedCache
	cleanupWG          sync.WaitGroup
	cleanupSem         chan struct{}
}

// AvatarStorageConfig configures Supabase Primary + Neon Object Storage Fallback for user avatars.
type AvatarStorageConfig struct {
	SupabaseURL        string
	SupabaseServiceKey string

	NeonStorageBucket          string
	NeonStorageEndpoint        string
	NeonStorageRegion          string
	NeonStorageAccessKeyID     string
	NeonStorageSecretAccessKey string
	NeonStorageUseCase         string
}

// NewFailoverAvatarStore wraps primary (Supabase) and fallback (Neon Object Storage) avatar stores.
func NewFailoverAvatarStore(primary, fallback AvatarObjectStore) *FailoverAvatarStore {
	return &FailoverAvatarStore{
		primary:        primary,
		fallback:       fallback,
		writeCooldown:  defaultAvatarWriteCooldown,
		outageCooldown: defaultAvatarOutageCooldown,
		nowFn:          time.Now,
		fallbackHints: limiter.NewBoundedCache(limiter.BoundedCacheConfig{
			MaxEntries: maxFallbackHintEntries,
		}),
		cleanupSem: make(chan struct{}, 16),
	}
}

// Close waits for bounded in-flight failover cleanup deletes up to ctx deadline and stops cache state.
func (f *FailoverAvatarStore) Close(ctx context.Context) error {
	if f == nil {
		return nil
	}
	if f.fallbackHints != nil {
		f.fallbackHints.Stop()
	}
	done := make(chan struct{})
	go func() {
		f.cleanupWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *FailoverAvatarStore) scheduleCleanup(fn func(context.Context)) {
	if f.cleanupSem == nil {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		fn(cleanCtx)
		return
	}
	select {
	case f.cleanupSem <- struct{}{}:
	default:
		return
	}
	f.cleanupWG.Add(1)
	go func() {
		defer f.cleanupWG.Done()
		defer func() { <-f.cleanupSem }()
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		fn(cleanCtx)
	}()
}

// BuildAvatarStorage builds the avatar storage stack: Neon Object Storage Primary -> Supabase Storage Fallback.
// Neon Object Storage is strictly scoped to user avatars/media (`uploads`) when configured cleanly.
func BuildAvatarStorage(cfg AvatarStorageConfig) AvatarObjectStore {
	var primary AvatarObjectStore
	useCase := strings.ToLower(strings.TrimSpace(cfg.NeonStorageUseCase))
	neonAllowed := useCase == "" || useCase == "avatar_and_media_only" || useCase == "avatar" || useCase == "avatars"
	if neonAllowed &&
		strings.TrimSpace(cfg.NeonStorageEndpoint) != "" &&
		strings.TrimSpace(cfg.NeonStorageAccessKeyID) != "" &&
		strings.TrimSpace(cfg.NeonStorageSecretAccessKey) != "" {
		bucket := strings.TrimSpace(cfg.NeonStorageBucket)
		if bucket == "" {
			bucket = "uploads"
		}
		region := strings.TrimSpace(cfg.NeonStorageRegion)
		if region == "" {
			region = "us-east-1"
		}
		neonStore, err := NewRawS3ObjectStore(S3Config{
			Endpoint:        cfg.NeonStorageEndpoint,
			Region:          region,
			Bucket:          bucket,
			AccessKeyID:     cfg.NeonStorageAccessKeyID,
			SecretAccessKey: cfg.NeonStorageSecretAccessKey,
			ForcePathStyle:  true,
		})
		if err != nil {
			slog.Warn("Neon avatar object storage primary init warning", "error", err)
		} else {
			primary = neonStore
		}
	}

	var fallback AvatarObjectStore
	if strings.TrimSpace(cfg.SupabaseURL) != "" && strings.TrimSpace(cfg.SupabaseServiceKey) != "" {
		fallback = NewSupabaseStorageDriver(cfg.SupabaseURL, cfg.SupabaseServiceKey)
	}

	if primary == nil && fallback == nil {
		return nil
	}
	if primary == nil {
		return fallback
	}
	if fallback == nil {
		return primary
	}
	return NewFailoverAvatarStore(primary, fallback)
}

// UploadArtifact tries Supabase first (unless currently in cooldown from quota/full/outage),
// and smoothly writes to Neon Object Storage on any primary failure without surfacing errors.
func (f *FailoverAvatarStore) UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error) {
	if f.primary == nil && f.fallback == nil {
		return "", errors.New("no avatar storage driver configured")
	}
	if f.primary == nil {
		return f.fallback.UploadArtifact(ctx, bucketID, fileID, filename, data)
	}
	if f.fallback == nil {
		return f.primary.UploadArtifact(ctx, bucketID, fileID, filename, data)
	}

	payload, err := netguard.ReadBodyBounded(data, netguard.DefaultMaxArtifactBytes)
	if err != nil {
		return "", fmt.Errorf("read avatar payload: %w", err)
	}

	key := f.cacheKey(bucketID, fileID)
	if !f.shouldSkipPrimaryWrite() {
		id, primaryErr := f.primary.UploadArtifact(ctx, bucketID, fileID, filename, bytes.NewReader(payload))
		if primaryErr == nil {
			f.clearFallbackHint(key)
			// Best-effort cleanup of older fallback object so overwritten avatars never serve stale bytes.
			b, k := bucketID, fileID
			f.scheduleCleanup(func(cleanCtx context.Context) {
				_ = f.fallback.DeleteArtifact(cleanCtx, b, k)
			})
			return id, nil
		}
		f.recordPrimaryWriteFailure(primaryErr)
		slog.Warn("Primary avatar storage upload failed; failing over to Neon Object Storage",
			"bucket", bucketID, "file_id", fileID, "error", primaryErr)
	}

	id, fallbackErr := f.fallback.UploadArtifact(ctx, bucketID, fileID, filename, bytes.NewReader(payload))
	if fallbackErr != nil {
		return "", fmt.Errorf("avatar upload failed on both primary and Neon fallback: %w", fallbackErr)
	}

	f.markFallbackPreferred(key)
	// If Supabase simply hit storage quota, deleting an older version on Supabase frees space and avoids stale reads.
	b, k := bucketID, fileID
	f.scheduleCleanup(func(cleanCtx context.Context) {
		_ = f.primary.DeleteArtifact(cleanCtx, b, k)
	})

	return id, nil
}

// DownloadArtifact checks primary -> fallback seamlessly (respecting recent fallback writes and outage cooldowns).
func (f *FailoverAvatarStore) DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error) {
	if f.primary == nil && f.fallback == nil {
		return nil, errors.New("no avatar storage driver configured")
	}
	if f.primary == nil {
		return f.fallback.DownloadArtifact(ctx, bucketID, fileID)
	}
	if f.fallback == nil {
		return f.primary.DownloadArtifact(ctx, bucketID, fileID)
	}

	key := f.cacheKey(bucketID, fileID)
	if f.isFallbackPreferred(key) {
		if data, err := f.fallback.DownloadArtifact(ctx, bucketID, fileID); err == nil && len(data) > 0 {
			return data, nil
		}
	}

	var primaryErr error
	if !f.shouldSkipPrimaryRead() {
		data, err := f.primary.DownloadArtifact(ctx, bucketID, fileID)
		if err == nil && len(data) > 0 {
			return data, nil
		}
		primaryErr = err
		if err != nil && !isStorageNotFoundError(err) && isOutageError(err) {
			f.recordPrimaryOutage()
		}
	}

	data, fallbackErr := f.fallback.DownloadArtifact(ctx, bucketID, fileID)
	if fallbackErr == nil && len(data) > 0 {
		return data, nil
	}
	if primaryErr != nil {
		return nil, primaryErr
	}
	return nil, fallbackErr
}

// DeleteArtifact deletes the avatar cleanly from both Supabase and Neon Object Storage.
func (f *FailoverAvatarStore) DeleteArtifact(ctx context.Context, bucketID, fileID string) error {
	f.clearFallbackHint(f.cacheKey(bucketID, fileID))

	var errs []error
	if f.primary != nil {
		if err := f.primary.DeleteArtifact(ctx, bucketID, fileID); err != nil && !isStorageNotFoundError(err) {
			errs = append(errs, fmt.Errorf("primary delete: %w", err))
		}
	}
	if f.fallback != nil {
		if err := f.fallback.DeleteArtifact(ctx, bucketID, fileID); err != nil && !isStorageNotFoundError(err) {
			errs = append(errs, fmt.Errorf("fallback delete: %w", err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (f *FailoverAvatarStore) cacheKey(bucketID, fileID string) string {
	return strings.TrimSpace(bucketID) + "::" + strings.TrimSpace(fileID)
}

func (f *FailoverAvatarStore) shouldSkipPrimaryWrite() bool {
	now := f.nowFn()
	f.mu.RLock()
	defer f.mu.RUnlock()
	return now.Before(f.primaryWriteDownTo) || now.Before(f.primaryReadDownTo)
}

func (f *FailoverAvatarStore) shouldSkipPrimaryRead() bool {
	now := f.nowFn()
	f.mu.RLock()
	defer f.mu.RUnlock()
	return now.Before(f.primaryReadDownTo)
}

func (f *FailoverAvatarStore) recordPrimaryWriteFailure(err error) {
	now := f.nowFn()
	f.mu.Lock()
	defer f.mu.Unlock()
	if isQuotaOrCapacityError(err) {
		f.primaryWriteDownTo = now.Add(f.writeCooldown)
		return
	}
	if isOutageError(err) {
		f.primaryReadDownTo = now.Add(f.outageCooldown)
		f.primaryWriteDownTo = now.Add(f.outageCooldown)
		return
	}
	f.primaryWriteDownTo = now.Add(f.outageCooldown)
}

func (f *FailoverAvatarStore) recordPrimaryOutage() {
	now := f.nowFn()
	f.mu.Lock()
	f.primaryReadDownTo = now.Add(f.outageCooldown)
	f.mu.Unlock()
}

func (f *FailoverAvatarStore) markFallbackPreferred(key string) {
	if f.fallbackHints == nil {
		return
	}
	now := f.nowFn()
	f.fallbackHints.Set(context.Background(), key, now, 24*time.Hour)
}

func (f *FailoverAvatarStore) clearFallbackHint(key string) {
	if f.fallbackHints == nil {
		return
	}
	f.fallbackHints.Delete(key)
}

func (f *FailoverAvatarStore) isFallbackPreferred(key string) bool {
	if f.fallbackHints == nil {
		return false
	}
	val, ok := f.fallbackHints.Get(context.Background(), key)
	if !ok {
		return false
	}
	ts, ok := val.(time.Time)
	if !ok {
		f.fallbackHints.Delete(key)
		return false
	}
	if f.nowFn().Sub(ts) > 24*time.Hour {
		f.clearFallbackHint(key)
		return false
	}
	return true
}

func isStorageNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var noSuchKey *types.NoSuchKey
	var notFound *types.NotFound
	if errors.As(err, &noSuchKey) || errors.As(err, &notFound) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		if code == "NoSuchKey" || code == "NotFound" || code == "404" {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "status 404") ||
		strings.Contains(msg, "http 404") ||
		strings.Contains(msg, "nosuchkey") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "not_found")
}

func isQuotaOrCapacityError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"status 402", "status 413", "status 507",
		"http 402", "http 413", "http 507",
		"quota", "storage full", "insufficient storage", "payload too large",
		"exceeded", "storage limit", "maximum size", "capacity",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func isOutageError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"status 429", "status 500", "status 502", "status 503", "status 504",
		"http 429", "http 500", "http 502", "http 503", "http 504",
		"timeout", "deadline exceeded", "connection refused", "no such host",
		"dial tcp", "tls:", "eof", "unreachable", "unavailable",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
