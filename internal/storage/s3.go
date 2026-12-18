// Package storage provides production-grade artifact storage drivers.
package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/klauspost/compress/zstd"
	"github.com/scandrix/backend/internal/netguard"
)

// Zstandard frame magic bytes (0xFD2FB528 in little-endian format).
var zstdMagicBytes = []byte{0x28, 0xB5, 0x2F, 0xFD}

// S3Config holds configuration parameters for the AWS S3 / Cloudflare R2 storage driver.
type S3Config struct {
	Endpoint        string
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	ForcePathStyle  bool
}

// S3StorageDriver implements Driver using AWS S3 / Cloudflare R2 / LocalStack
// with high-throughput zstandard (zstd) compression for all review diffs, AST dumps,
// and audit artifacts.
type S3StorageDriver struct {
	client        *s3.Client
	defaultBucket string
	region        string
	encoder       *zstd.Encoder
	decoder       *zstd.Decoder
}

// newS3Client builds an S3-compatible AWS SDK v2 client from S3Config, sharing redirect-safe
// custom gateway handling between artifact storage and Neon avatar/media object storage.
func newS3Client(cfg S3Config) (*s3.Client, string) {
	region := cfg.Region
	if region == "" {
		region = "ap-south-1"
	}

	opts := s3.Options{
		Region:       region,
		UsePathStyle: cfg.ForcePathStyle,
	}

	if cfg.Endpoint != "" {
		trimmedEndpoint := strings.TrimRight(cfg.Endpoint, "/")
		opts.BaseEndpoint = aws.String(trimmedEndpoint)
		opts.UsePathStyle = true // Path style is required by LocalStack, MinIO, Neon Object Storage, and custom S3 gateways
		opts.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		opts.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		opts.HTTPClient = newCustomS3HTTPClient(trimmedEndpoint)
	}

	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		opts.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")
	}

	return s3.New(opts), region
}

// NewS3StorageDriver initializes an S3-compatible storage driver with zstd compression.
func NewS3StorageDriver(cfg S3Config) (*S3StorageDriver, error) {
	client, region := newS3Client(cfg)

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, fmt.Errorf("initialize zstd encoder: %w", err)
	}

	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(64*1024*1024))
	if err != nil {
		enc.Close()
		return nil, fmt.Errorf("initialize zstd decoder: %w", err)
	}

	return &S3StorageDriver{
		client:        client,
		defaultBucket: cfg.Bucket,
		region:        region,
		encoder:       enc,
		decoder:       dec,
	}, nil
}

// newCustomS3HTTPClient returns an HTTP client for custom S3 gateways (e.g. Backblaze B2) that follows CDN data redirects (301/302/303/307/308) while stripping SigV4
// auth headers on cross-host hops and refusing protocol downgrades outside localhost.
func newCustomS3HTTPClient(baseEndpoint string) *http.Client {
	allowHTTP := false
	if parsed, err := url.Parse(baseEndpoint); err == nil {
		host := strings.ToLower(parsed.Hostname())
		allowHTTP = parsed.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
	}

	return &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			if req.URL.Scheme != "https" && !(allowHTTP && req.URL.Scheme == "http") {
				return fmt.Errorf("refusing non-https redirect scheme %q", req.URL.Scheme)
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("X-Amz-Security-Token")
				req.Header.Del("X-Amz-Date")
				req.Header.Del("X-Amz-Content-Sha256")
			}
			return nil
		},
	}
}

// Close releases zstd compression buffers and resources.
func (s *S3StorageDriver) Close() {
	if s.encoder != nil {
		s.encoder.Close()
	}
	if s.decoder != nil {
		s.decoder.Close()
	}
}

// EnsureBucket verifies that the given bucket exists, attempting creation if missing.
func (s *S3StorageDriver) EnsureBucket(ctx context.Context, bucket string) error {
	targetBucket := bucket
	if targetBucket == "" {
		targetBucket = s.defaultBucket
	}
	if targetBucket == "" {
		return errors.New("no bucket specified")
	}

	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(targetBucket),
	})
	if err == nil {
		return nil
	}

	createInput := &s3.CreateBucketInput{
		Bucket: aws.String(targetBucket),
	}
	if s.region != "" && s.region != "us-east-1" {
		createInput.CreateBucketConfiguration = &types.CreateBucketConfiguration{
			LocationConstraint: types.BucketLocationConstraint(s.region),
		}
	}

	_, err = s.client.CreateBucket(ctx, createInput)
	if err != nil {
		var bAlreadyExists *types.BucketAlreadyExists
		var bAlreadyOwned *types.BucketAlreadyOwnedByYou
		if errors.As(err, &bAlreadyExists) || errors.As(err, &bAlreadyOwned) ||
			strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") ||
			strings.Contains(err.Error(), "BucketAlreadyExists") {
			return nil
		}
		return fmt.Errorf("failed creating S3 bucket %s: %w", targetBucket, err)
	}

	return nil
}

// UploadArtifact compresses the raw artifact stream using Zstandard (zstd) and uploads it to S3.
func (s *S3StorageDriver) UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error) {
	rawBytes, err := netguard.ReadBodyBounded(data, netguard.DefaultMaxArtifactBytes)
	if err != nil {
		return "", fmt.Errorf("read artifact data: %w", err)
	}

	// Compress raw bytes using zstd
	compressed := s.encoder.EncodeAll(rawBytes, make([]byte, 0, len(rawBytes)/2))

	targetBucket := s.defaultBucket
	targetKey := fileID
	if targetBucket == "" {
		targetBucket = bucketID
	} else if bucketID != "" && bucketID != targetBucket {
		targetKey = fmt.Sprintf("%s/%s", bucketID, fileID)
	}

	if targetBucket == "" {
		return "", errors.New("s3 upload target bucket cannot be empty")
	}

	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:          aws.String(targetBucket),
		Key:             aws.String(targetKey),
		Body:            bytes.NewReader(compressed),
		ContentEncoding: aws.String("zstd"),
		ContentType:     aws.String("application/zstd"),
		Metadata: map[string]string{
			"original-filename": filename,
			"compression":       "zstd",
			"uploaded-at":       time.Now().UTC().Format(time.RFC3339),
		},
	})
	if err != nil {
		return "", fmt.Errorf("s3 put object (%s/%s): %w", targetBucket, targetKey, err)
	}

	return fileID, nil
}

// DownloadArtifact retrieves the object from S3 and transparently decompresses it with zstd.
// If the payload was uncompressed, it returns the raw payload cleanly.
func (s *S3StorageDriver) DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error) {
	targetBucket := s.defaultBucket
	targetKey := fileID
	if targetBucket == "" {
		targetBucket = bucketID
	} else if bucketID != "" && bucketID != targetBucket {
		targetKey = fmt.Sprintf("%s/%s", bucketID, fileID)
	}

	if targetBucket == "" {
		return nil, errors.New("s3 download target bucket cannot be empty")
	}

	resp, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(targetBucket),
		Key:    aws.String(targetKey),
	})
	if err != nil {
		// Fallback attempt: if stored under fileID directly instead of bucketID/fileID
		if targetKey != fileID {
			fallbackResp, fallbackErr := s.client.GetObject(ctx, &s3.GetObjectInput{
				Bucket: aws.String(targetBucket),
				Key:    aws.String(fileID),
			})
			if fallbackErr == nil {
				resp = fallbackResp
				err = nil
			}
		}
	}

	if err != nil {
		return nil, fmt.Errorf("s3 get object (%s/%s): %w", targetBucket, targetKey, err)
	}
	defer resp.Body.Close()

	const maxS3ObjectReadBytes = netguard.DefaultMaxArtifactBytes
	bodyBytes, err := netguard.ReadBodyBounded(resp.Body, maxS3ObjectReadBytes)
	if err != nil {
		return nil, fmt.Errorf("read s3 object body: %w", err)
	}

	// Decompress if zstd compressed (magic header or ContentEncoding header)
	if isZstdCompressed(bodyBytes) || (resp.ContentEncoding != nil && strings.EqualFold(*resp.ContentEncoding, "zstd")) {
		decompressed, err := s.decoder.DecodeAll(bodyBytes, nil)
		if err != nil {
			return nil, fmt.Errorf("decompress zstd payload: %w", err)
		}
		if int64(len(decompressed)) > maxS3ObjectReadBytes {
			return nil, fmt.Errorf("decompressed s3 artifact exceeds max size (%d bytes)", maxS3ObjectReadBytes)
		}
		return decompressed, nil
	}

	return bodyBytes, nil
}

// DeleteArtifact deletes an artifact object idempotently from S3-compatible storage, ignoring 404/NoSuchKey errors.
func (s *S3StorageDriver) DeleteArtifact(ctx context.Context, bucketID, fileID string) error {
	if s == nil || s.client == nil {
		return errors.New("s3 storage driver unavailable")
	}
	targetBucket := s.defaultBucket
	targetKey := strings.TrimLeft(strings.TrimSpace(fileID), "/")
	cleanBucket := strings.Trim(strings.TrimSpace(bucketID), "/")
	if targetBucket == "" {
		targetBucket = cleanBucket
	} else if cleanBucket != "" && cleanBucket != targetBucket {
		targetKey = fmt.Sprintf("%s/%s", cleanBucket, targetKey)
	}
	if targetBucket == "" {
		return errors.New("s3 delete target bucket cannot be empty")
	}
	if targetKey == "" {
		return errors.New("s3 delete target key cannot be empty")
	}

	keys := []string{targetKey}
	bareKey := strings.TrimLeft(strings.TrimSpace(fileID), "/")
	if bareKey != "" && bareKey != targetKey {
		keys = append(keys, bareKey)
	}
	for _, k := range keys {
		_, delErr := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(targetBucket),
			Key:    aws.String(k),
		})
		if delErr != nil && !isStorageNotFoundError(delErr) {
			return fmt.Errorf("s3 delete object (%s/%s): %w", targetBucket, k, delErr)
		}
	}
	return nil
}

// PutRawObject uploads uncompressed media/log objects (e.g. video/mp4, image/webp, text/plain)
// without Content-Encoding: zstd so S3/R2/B2 supports HTTP Accept-Ranges: bytes seeking.
func (s *S3StorageDriver) PutRawObject(ctx context.Context, key, contentType string, body io.Reader, size int64, kmsKeyID string) error {
	if s == nil || s.client == nil {
		return errors.New("s3 storage driver unavailable")
	}
	if strings.TrimSpace(s.defaultBucket) == "" {
		return errors.New("s3 raw upload target bucket cannot be empty")
	}
	cleanKey := strings.TrimLeft(strings.TrimSpace(key), "/")
	if cleanKey == "" {
		return errors.New("s3 raw upload key cannot be empty")
	}
	if body == nil {
		return errors.New("s3 raw upload body cannot be nil")
	}
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		ct = "application/octet-stream"
	}

	input := &s3.PutObjectInput{
		Bucket:      aws.String(s.defaultBucket),
		Key:         aws.String(cleanKey),
		Body:        body,
		ContentType: aws.String(ct),
	}
	if size >= 0 {
		input.ContentLength = aws.Int64(size)
	}
	if trimmedKMS := strings.TrimSpace(kmsKeyID); trimmedKMS != "" {
		input.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		input.SSEKMSKeyId = aws.String(trimmedKMS)
	}

	if _, err := s.client.PutObject(ctx, input); err != nil {
		return fmt.Errorf("s3 put raw object (%s/%s): %w", s.defaultBucket, cleanKey, err)
	}
	return nil
}

// PresignGetObject generates a short-lived pre-signed GET URL for raw S3 objects (defaulting to 5 minutes).
func (s *S3StorageDriver) PresignGetObject(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if s == nil || s.client == nil {
		return "", errors.New("s3 storage driver unavailable")
	}
	if strings.TrimSpace(s.defaultBucket) == "" {
		return "", errors.New("s3 presign bucket cannot be empty")
	}
	cleanKey := strings.TrimLeft(strings.TrimSpace(key), "/")
	if cleanKey == "" {
		return "", errors.New("s3 presign key cannot be empty")
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}

	presigner := s3.NewPresignClient(s.client)
	presigned, err := presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.defaultBucket),
		Key:    aws.String(cleanKey),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("s3 presign get object (%s/%s): %w", s.defaultBucket, cleanKey, err)
	}
	return presigned.URL, nil
}

// isZstdCompressed checks if the slice starts with the standard Zstandard magic header.
func isZstdCompressed(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	return b[0] == zstdMagicBytes[0] &&
		b[1] == zstdMagicBytes[1] &&
		b[2] == zstdMagicBytes[2] &&
		b[3] == zstdMagicBytes[3]
}
