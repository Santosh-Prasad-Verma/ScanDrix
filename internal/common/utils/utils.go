// Package utils provides bot user identification, concurrent batch execution, and in-memory ZIP archiving for ScanDrix.
package utils

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
)

var knownBotUsers = map[string]struct{}{
	"dependabot":             {},
	"dependabot[bot]":        {},
	"github-actions":         {},
	"github-actions[bot]":    {},
	"renovate":               {},
	"renovate[bot]":          {},
	"greenkeeper[bot]":       {},
	"snyk-bot":               {},
	"codecov[bot]":           {},
	"sonarcloud[bot]":        {},
	"scandrix":               {},
	"scandrix[bot]":          {},
	"drixy":                  {},
	"drixy[bot]":             {},
}

var botLoginFragments = []string{
	"[bot]",
	"dependabot",
	"renovate",
	"renovatebot",
	"github-actions",
	"gitlab-bot",
	"scandrix-bot",
	"drixy-bot",
	"mergify",
}

// IsBotUser determines whether a username or author represents an automated bot.
func IsBotUser(username string) bool {
	if username == "" {
		return false
	}
	u := strings.ToLower(strings.TrimSpace(username))
	if _, ok := knownBotUsers[u]; ok {
		return true
	}
	for _, fragment := range botLoginFragments {
		if strings.Contains(u, fragment) {
			return true
		}
	}
	if strings.HasSuffix(u, "[bot]") || strings.HasSuffix(u, "-bot") || strings.HasPrefix(u, "bot-") {
		return true
	}
	if strings.HasPrefix(u, "project_") && strings.HasSuffix(u, "_bot") {
		return true
	}
	return false
}

// BatchResult wraps output and error from concurrent worker batch execution.
type BatchResult[R any] struct {
	Index  int
	Output R
	Error  error
}

// BatchExecute executes fn concurrently for each item in items with max concurrency limit.
func BatchExecute[T any, R any](ctx context.Context, items []T, concurrency int, fn func(ctx context.Context, item T, index int) (R, error)) ([]R, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if concurrency <= 0 {
		concurrency = 4
	}
	if concurrency > len(items) {
		concurrency = len(items)
	}

	results := make([]R, len(items))
	errs := make([]error, len(items))

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for i, item := range items {
		wg.Add(1)
		go func(idx int, itm T) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}

			out, err := fn(ctx, itm, idx)
			if err != nil {
				errs[idx] = err
			} else {
				results[idx] = out
			}
		}(i, item)
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return results, err
		}
	}
	return results, nil
}

// CreateZipArchive bundles a map of relative file paths and byte content into an in-memory ZIP byte slice.
func CreateZipArchive(files map[string][]byte) ([]byte, error) {
	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)

	for path, content := range files {
		cleanPath := strings.TrimPrefix(path, "/")
		fw, err := zw.Create(cleanPath)
		if err != nil {
			return nil, fmt.Errorf("failed to create zip entry %q: %w", path, err)
		}
		if _, err := fw.Write(content); err != nil {
			return nil, fmt.Errorf("failed to write zip content for %q: %w", path, err)
		}
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("failed to finalize zip archive: %w", err)
	}

	return buf.Bytes(), nil
}

const (
	maxZipArchiveEntries    = 500
	maxZipSingleEntryBytes  = 5 * 1024 * 1024
	maxZipTotalExtractBytes = 25 * 1024 * 1024
)

// ExtractZipArchive extracts an in-memory ZIP byte slice into a map of relative file paths and bytes.
func ExtractZipArchive(zipData []byte) (map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		return nil, fmt.Errorf("failed to read zip header: %w", err)
	}
	if len(zr.File) > maxZipArchiveEntries {
		return nil, fmt.Errorf("zip archive contains too many entries (%d > %d)", len(zr.File), maxZipArchiveEntries)
	}

	extracted := make(map[string][]byte)
	var totalBytes int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("zip entry %q is a symlink, which is prohibited", f.Name)
		}
		cleanPath, pathErr := sanitizeZipEntryPath(f.Name)
		if pathErr != nil {
			return nil, pathErr
		}
		if _, duplicate := extracted[cleanPath]; duplicate {
			return nil, fmt.Errorf("zip archive contains duplicate normalized entry %q", cleanPath)
		}
		if f.UncompressedSize64 > maxZipSingleEntryBytes {
			return nil, fmt.Errorf("zip entry %q exceeds max uncompressed size limit", cleanPath)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("failed to open zip file %q: %w", cleanPath, err)
		}
		content, err := io.ReadAll(io.LimitReader(rc, maxZipSingleEntryBytes+1))
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read zip file %q: %w", cleanPath, err)
		}
		if int64(len(content)) > maxZipSingleEntryBytes {
			return nil, fmt.Errorf("zip entry %q exceeds max uncompressed size limit (%d bytes)", cleanPath, maxZipSingleEntryBytes)
		}
		totalBytes += int64(len(content))
		if totalBytes > maxZipTotalExtractBytes {
			return nil, fmt.Errorf("zip archive exceeded total decompressed size limit (%d bytes)", maxZipTotalExtractBytes)
		}
		extracted[cleanPath] = content
	}

	return extracted, nil
}

func sanitizeZipEntryPath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("zip entry contains null byte")
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return "", fmt.Errorf("zip entry %q uses prohibited absolute path", raw)
	}
	if len(norm) >= 2 && norm[1] == ':' {
		return "", fmt.Errorf("zip entry %q uses prohibited drive prefix", raw)
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("zip entry %q attempts path traversal", raw)
		}
	}
	clean := path.Clean(norm)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("zip entry %q resolves outside archive root", raw)
	}
	return clean, nil
}
