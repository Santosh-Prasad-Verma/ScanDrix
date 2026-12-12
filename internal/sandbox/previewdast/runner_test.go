// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package previewdast

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreviewDASTRunner_EnforcesAllowlistAuthSSRFAndPathGuards(t *testing.T) {
	root := t.TempDir()
	specFile := filepath.Join(root, "openapi.json")
	require.NoError(t, os.WriteFile(specFile, []byte(`{"openapi":"3.1.0"}`), 0o600))

	t.Run("disabled fail-closed returns disabled status with reason", func(t *testing.T) {
		r := NewRunner(Config{Enabled: false})
		res, err := r.Run(context.Background(), Request{
			TargetURL:           "https://staging.example.com",
			AllowedTargets:      []string{"https://staging.example.com"},
			WorkspaceAuthorized: true,
		})
		require.NoError(t, err)
		assert.Equal(t, "disabled", res.Status)
		assert.Equal(t, "dast_runner_disabled", res.UnavailableReason)
	})

	t.Run("denies missing workspace authorization", func(t *testing.T) {
		r := NewRunner(Config{Enabled: true})
		res, err := r.Run(context.Background(), Request{
			TargetURL:           "https://staging.example.com",
			AllowedTargets:      []string{"https://staging.example.com"},
			WorkspaceAuthorized: false,
		})
		require.ErrorIs(t, err, ErrAuthorizationMissing)
		assert.Equal(t, "denied", res.Status)
	})

	t.Run("denies wildcard allowlist and unapproved target origins", func(t *testing.T) {
		r := NewRunner(Config{Enabled: true})

		_, err := r.Run(context.Background(), Request{
			TargetURL:           "https://staging.example.com",
			AllowedTargets:      []string{"https://*.example.com"},
			WorkspaceAuthorized: true,
		})
		require.ErrorIs(t, err, ErrWildcardNotAllowed)

		_, err = r.Run(context.Background(), Request{
			TargetURL:           "https://evil.example.com/api",
			AllowedTargets:      []string{"https://staging.example.com"},
			WorkspaceAuthorized: true,
		})
		require.ErrorIs(t, err, ErrTargetNotAllowlisted)
	})

	t.Run("blocks cloud metadata SSRF even if placed in allowlist", func(t *testing.T) {
		r := NewRunner(Config{Enabled: true})
		_, err := r.Run(context.Background(), Request{
			TargetURL:           "http://169.254.169.254/latest/meta-data/",
			AllowedTargets:      []string{"http://169.254.169.254"},
			WorkspaceAuthorized: true,
		})
		require.ErrorIs(t, err, ErrTargetNotAllowlisted)
	})

	t.Run("rejects path traversal on OpenAPI spec path", func(t *testing.T) {
		r := NewRunner(Config{
			Enabled:           true,
			AllowLocalPreview: true,
			WorkspaceRoot:     root,
			LookPathFn:        func(s string) (string, error) { return "/usr/bin/" + s, nil },
			ExecFn: func(_ context.Context, _ string, _ []string) ([]byte, []byte, int, error) {
				t.Fatal("container must never execute when OpenAPI spec escapes root")
				return nil, nil, 0, nil
			},
		})
		res, err := r.Run(context.Background(), Request{
			TargetURL:           "http://127.0.0.1:8080/preview",
			AllowedTargets:      []string{"http://127.0.0.1:8080"},
			WorkspaceAuthorized: true,
			OpenAPISpecPath:     "../../etc/passwd",
		})
		require.Error(t, err)
		assert.Equal(t, "denied", res.Status)
		assert.Equal(t, "unsafe_openapi_spec_path", res.UnavailableReason)
	})

	t.Run("runs hardened container args and parses JSON findings on authorized target", func(t *testing.T) {
		var capturedBin string
		var capturedArgs []string
		r := NewRunner(Config{
			Enabled:           true,
			AllowLocalPreview: true,
			RuntimeBinary:     "docker",
			Image:             "ghcr.io/scandrix/preview-dast:v1",
			WorkspaceRoot:     root,
			DefaultTimeout:    10 * time.Second,
			LookPathFn:        func(s string) (string, error) { return "/usr/bin/" + s, nil },
			ExecFn: func(_ context.Context, binary string, args []string) ([]byte, []byte, int, error) {
				capturedBin = binary
				capturedArgs = append([]string(nil), args...)
				return []byte(`{"findings":[{"title":"Reflected XSS in /search","description":"Unsanitized query param q echoed into HTML","severity":"HIGH","endpoint":"/search?q=","cwe":"CWE-79"}]}`), nil, 0, nil
			},
		})
		res, err := r.Run(context.Background(), Request{
			WorkspaceID:         uuid.New(),
			RepositoryID:        uuid.New(),
			ScanID:              uuid.New(),
			TargetURL:           "http://127.0.0.1:8080/app",
			AllowedTargets:      []string{"http://127.0.0.1:8080"},
			WorkspaceAuthorized: true,
			OpenAPISpecPath:     "openapi.json",
			ScanMode:            "quick",
		})
		require.NoError(t, err)
		assert.Equal(t, "completed", res.Status)
		assert.Equal(t, "/usr/bin/docker", capturedBin)
		assert.Contains(t, capturedArgs, "--cap-drop=ALL")
		assert.Contains(t, capturedArgs, "--read-only")
		assert.Contains(t, capturedArgs, "http://127.0.0.1:8080/app")
		assert.Contains(t, capturedArgs, "--openapi")
		require.Len(t, res.Findings, 1)
		assert.Equal(t, "high", res.Findings[0].Severity)
		assert.Equal(t, "CWE-79", res.Findings[0].CWE)
	})
}
