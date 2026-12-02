package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
)

// Driver defines the contract for object storage operations.
type Driver interface {
	UploadArtifact(ctx context.Context, bucketID, fileID, filename string, data io.Reader) (string, error)
	DownloadArtifact(ctx context.Context, bucketID, fileID string) ([]byte, error)
}

// DualRailStorage wraps a primary storage driver (e.g. AWS S3 with zstd compression) and automatically
// fails over to a secondary storage driver (e.g. Supabase Storage) if the primary fails.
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

	payload, readErr := io.ReadAll(data)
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
