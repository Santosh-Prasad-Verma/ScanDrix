package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/scandrix/backend/internal/netguard"
)

// Driver defines the contract for object storage operations.
type Driver interface {
	UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error)
	DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error)
}

// ArtifactDeleter is optionally implemented by drivers supporting object deletion across storage rails.
type ArtifactDeleter interface {
	DeleteArtifact(ctx context.Context, bucketID, fileID string) error
}

// DualRailStorage wraps the primary object storage driver (Backblaze B2 / S3-compatible with zstd
// compression) with optional fallback support. Avatar storage is kept separate in FailoverAvatarStore.
type DualRailStorage struct {
	Primary  Driver
	Fallback Driver
}

// NewDualRailStorage creates a dual-rail storage instance.
func NewDualRailStorage(primary, fallback Driver) *DualRailStorage {
	return &DualRailStorage{
		Primary:  primary,
		Fallback: fallback,
	}
}

// BuildS3Storage initializes the primary Backblaze B2 / S3-compatible artifact store.
func BuildS3Storage(primaryCfg S3Config) (*DualRailStorage, error) {
	var primary Driver
	var initErr error

	if strings.TrimSpace(primaryCfg.Bucket) != "" {
		drv, err := NewS3StorageDriver(primaryCfg)
		if err != nil {
			initErr = fmt.Errorf("primary s3 storage: %w", err)
		} else {
			primary = drv
		}
	}

	return NewDualRailStorage(primary, nil), initErr
}

// UploadArtifact attempts to upload to the primary driver, failing over to fallback on error.
// When both drivers are configured, the stream is buffered once so fallback never reads an
// exhausted io.Reader as a 0-byte payload after primary fails.
func (d *DualRailStorage) UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error) {
	if d.Primary == nil && d.Fallback == nil {
		return "", fmt.Errorf("no storage driver configured")
	}
	if d.Primary == nil {
		return d.Fallback.UploadArtifact(ctx, bucketID, fileID, filename, data)
	}
	if d.Fallback == nil {
		return d.Primary.UploadArtifact(ctx, bucketID, fileID, filename, data)
	}

	payload, readErr := netguard.ReadBodyBounded(data, netguard.DefaultMaxArtifactBytes)
	if readErr != nil {
		return "", fmt.Errorf("failed reading artifact stream: %w", readErr)
	}

	uploadedID, err := d.Primary.UploadArtifact(ctx, bucketID, fileID, filename, bytes.NewReader(payload))
	if err == nil {
		return uploadedID, nil
	}

	return d.Fallback.UploadArtifact(ctx, bucketID, fileID, filename, bytes.NewReader(payload))
}

// DownloadArtifact attempts to download from primary, failing over to fallback on error.
func (d *DualRailStorage) DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error) {
	if d.Primary == nil && d.Fallback == nil {
		return nil, fmt.Errorf("no storage driver configured")
	}
	if d.Primary == nil {
		return d.Fallback.DownloadArtifact(ctx, bucketID, fileID)
	}

	payload, err := d.Primary.DownloadArtifact(ctx, bucketID, fileID)
	if err == nil {
		return payload, nil
	}

	if d.Fallback != nil {
		return d.Fallback.DownloadArtifact(ctx, bucketID, fileID)
	}

	return nil, err
}

// DeleteArtifact unconditionally attempts object deletion on BOTH primary and fallback rails,
// ignoring transient outage hints or missing-object 404s so deletions never leave orphaned PII on one rail.
func (d *DualRailStorage) DeleteArtifact(ctx context.Context, bucketID, fileID string) error {
	if d == nil || (d.Primary == nil && d.Fallback == nil) {
		return nil
	}
	var errs []error
	if deleter, ok := d.Primary.(ArtifactDeleter); ok && d.Primary != nil {
		if err := deleter.DeleteArtifact(ctx, bucketID, fileID); err != nil && !isStorageNotFoundError(err) {
			errs = append(errs, fmt.Errorf("primary delete: %w", err))
		}
	}
	if deleter, ok := d.Fallback.(ArtifactDeleter); ok && d.Fallback != nil {
		if err := deleter.DeleteArtifact(ctx, bucketID, fileID); err != nil && !isStorageNotFoundError(err) {
			errs = append(errs, fmt.Errorf("fallback delete: %w", err))
		}
	}
	return errors.Join(errs...)
}
