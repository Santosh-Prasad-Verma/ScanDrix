// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev
// ═══════════════════════════════════════════════════════════════

package ci

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCITokenService_KeyValidation(t *testing.T) {
	// Test empty secret
	_, err := NewCITokenService("")
	assert.Error(t, err, "expected error for empty secret key")

	// Test whitespace secret
	_, err = NewCITokenService("    ")
	assert.Error(t, err, "expected error for whitespace secret key")

	// Test short secret (< 32 characters)
	_, err = NewCITokenService("short_secret_under_32_bytes")
	assert.Error(t, err, "expected error for secret key < 32 characters")

	// Test valid secret (>= 32 characters)
	svc, err := NewCITokenService("a_very_secure_and_long_secret_key_with_at_least_32_chars")
	assert.NoError(t, err)
	assert.NotNil(t, svc)
}

func TestCITokenService_Lifecycle(t *testing.T) {
	secret := "test_ci_signing_secret_key_abcdef_32_bytes_length"
	svc, err := NewCITokenService(secret)
	require.NoError(t, err)

	orgID := uuid.New()
	repoName := "scandrix/backend"
	permissions := []string{"ci:review", "ci:checks"}

	// 1. Issue Token
	tokenStr, claims, err := svc.IssueToken(orgID, "repo-123", repoName, permissions, 1*time.Hour)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(tokenStr, "scandrix_ci_"))
	assert.Equal(t, repoName, claims.RepoFullName)

	// 2. Validate Valid Token
	validatedClaims, err := svc.ValidateToken(tokenStr, repoName)
	require.NoError(t, err)
	assert.Equal(t, claims.TokenID, validatedClaims.TokenID)
	assert.Equal(t, orgID, validatedClaims.OrganizationID)
	assert.Equal(t, permissions, validatedClaims.Permissions)

	// 3. Reject Wrong Repo Scope
	_, err = svc.ValidateToken(tokenStr, "other-org/other-repo")
	assert.ErrorIs(t, err, ErrScopeMismatch)

	// 4. Reject Tampered Signature
	tampered := tokenStr[:len(tokenStr)-4] + "dead"
	_, err = svc.ValidateToken(tampered, repoName)
	assert.ErrorIs(t, err, ErrTokenSignature)

	// 5. Reject Revoked Token
	svc.RevokeToken(claims.TokenID)
	_, err = svc.ValidateToken(tokenStr, repoName)
	assert.ErrorIs(t, err, ErrTokenRevoked)

	// 6. Reject Expired Token
	expiredToken, _, err := svc.IssueToken(orgID, "repo-123", repoName, permissions, -10*time.Minute)
	require.NoError(t, err)
	_, err = svc.ValidateToken(expiredToken, repoName)
	assert.ErrorIs(t, err, ErrTokenExpired)
}

func TestCITokenService_ConcurrencyAndRace(t *testing.T) {
	secret := "test_ci_signing_secret_key_abcdef_32_bytes_length"
	svc, err := NewCITokenService(secret)
	require.NoError(t, err)

	orgID := uuid.New()
	repoName := "scandrix/backend"
	permissions := []string{"ci:review"}

	var wg sync.WaitGroup
	workers := 50
	tokens := make([]string, workers)
	claimIDs := make([]uuid.UUID, workers)

	// Issue concurrently
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok, cl, err := svc.IssueToken(orgID, "repo-1", repoName, permissions, 1*time.Hour)
			if err == nil {
				tokens[idx] = tok
				claimIDs[idx] = cl.TokenID
			}
		}(i)
	}
	wg.Wait()

	// Validate and revoke concurrently
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if tokens[idx] != "" {
				_, _ = svc.ValidateToken(tokens[idx], repoName)
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			if claimIDs[idx] != uuid.Nil {
				svc.RevokeToken(claimIDs[idx])
			}
		}(i)
	}
	wg.Wait()
}

// FuzzValidateCIToken ensures the token parser and signature validator never panic
// on arbitrary, corrupted, truncated, or malicious token inputs.
func FuzzValidateCIToken(f *testing.F) {
	secret := "test_ci_signing_secret_key_abcdef_32_bytes_length"
	svc, err := NewCITokenService(secret)
	if err != nil {
		f.Fatalf("failed to create service: %v", err)
	}

	// Seed corpus with valid token
	validToken, _, _ := svc.IssueToken(uuid.New(), "r1", "scandrix/backend", []string{"ci:read"}, time.Hour)
	f.Add(validToken)
	f.Add("")
	f.Add("scandrix_ci_")
	f.Add("scandrix_ci_invalid.payload.signature")
	f.Add("scandrix_ci_e30=.e30=")
	f.Add(strings.Repeat("A", 10000))
	f.Add("\x00\x01\x02\xff")

	f.Fuzz(func(t *testing.T, token string) {
		// Calling ValidateToken must return an error or valid claims, but NEVER panic
		_, _ = svc.ValidateToken(token, "scandrix/backend")
	})
}
