// Copyright 2026 ScanDrix AI. All rights reserved.
// Use of this source code is governed by an enterprise license.

package kernel

import (
	"fmt"
	"io"
)

const (
	// MaxProviderResponseBytes caps buffered LLM provider JSON responses to prevent memory exhaustion.
	MaxProviderResponseBytes int64 = 32 << 20
	// MaxEmbeddingResponseBytes caps buffered embedding API responses.
	MaxEmbeddingResponseBytes int64 = 8 << 20
)

// ReadBoundedBody reads r up to maxBytes and rejects payloads that exceed maxBytes.
func ReadBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxProviderResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds %d byte limit", maxBytes)
	}
	return data, nil
}
