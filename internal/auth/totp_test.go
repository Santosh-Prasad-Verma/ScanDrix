package auth_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

func TestTOTP_RFC6238AndSkew(t *testing.T) {
	// RFC 6238 ASCII seed "12345678901234567890" -> Base32 GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ
	const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

	// RFC 6238 Table 1 SHA1 test vector at T=59s -> 94287082 (mod 1e6 -> 287082)
	code, err := auth.GenerateTOTPCode(rfcSecret, time.Unix(59, 0).UTC())
	require.NoError(t, err)
	require.Equal(t, "287082", code)

	now := time.Unix(1700000010, 0).UTC()
	secret, err := auth.GenerateTOTPSecret()
	require.NoError(t, err)
	require.Len(t, secret, 32)

	uri := auth.BuildTOTPURI("ScanDrix", "alice@acme.dev", secret)
	require.True(t, strings.HasPrefix(uri, "otpauth://totp/ScanDrix:alice@acme.dev?"))
	require.Contains(t, uri, "secret="+secret)
	require.Contains(t, uri, "issuer=ScanDrix")

	curCode, err := auth.GenerateTOTPCode(secret, now)
	require.NoError(t, err)
	ok, err := auth.VerifyTOTPCode(secret, curCode, now)
	require.NoError(t, err)
	require.True(t, ok)

	// Adjacent +-30s skew window accepted cleanly
	prevCode, err := auth.GenerateTOTPCode(secret, now.Add(-30*time.Second))
	require.NoError(t, err)
	okPrev, err := auth.VerifyTOTPCode(secret, prevCode, now)
	require.NoError(t, err)
	require.True(t, okPrev)

	// Stale code outside +-30s rejected
	oldCode, err := auth.GenerateTOTPCode(secret, now.Add(-120*time.Second))
	require.NoError(t, err)
	if oldCode != curCode && oldCode != prevCode {
		okOld, err := auth.VerifyTOTPCode(secret, oldCode, now)
		require.NoError(t, err)
		require.False(t, okOld)
	}

	okMalformed, err := auth.VerifyTOTPCode(secret, "12ab56", now)
	require.NoError(t, err)
	require.False(t, okMalformed)
}

func TestBackupCodes_SingleUseAndHashed(t *testing.T) {
	plain, hashes, err := auth.GenerateBackupCodes(8)
	require.NoError(t, err)
	require.Len(t, plain, 8)
	require.Len(t, hashes, 8)

	for i, c := range plain {
		require.Regexp(t, `^[A-Z2-9]{4}-[A-Z2-9]{4}$`, c)
		require.NotEqual(t, c, hashes[i], "backup code digest must not contain plaintext")
	}

	// Normalization (lowercase / no dash) still verifies and consumes once
	normalized := strings.ToLower(strings.ReplaceAll(plain[2], "-", ""))
	remaining, matched := auth.VerifyAndConsumeBackupCode(normalized, hashes)
	require.True(t, matched)
	require.Len(t, remaining, 7)

	// Replay of the exact same backup code must fail
	remaining2, matched2 := auth.VerifyAndConsumeBackupCode(plain[2], remaining)
	require.False(t, matched2)
	require.Len(t, remaining2, 7)
}

func TestMFAChallengeToken_DomainSeparatedFromSessionTokens(t *testing.T) {
	a := auth.NewAuthenticator("unit-test-mfa-jwt-secret-32-bytes")
	userID := uuid.New()
	wsID := uuid.New()

	challengeTok, err := a.GenerateMFAChallengeToken(userID, wsID, models.RoleAdmin, "alice@acme.dev")
	require.NoError(t, err)

	// Challenge token MUST NOT authenticate normal API routes!
	_, err = a.VerifyToken(challengeTok)
	require.Error(t, err, "mfa_challenge token must never verify as session access token")

	// Normal access token MUST NOT bypass VerifyMFAChallengeToken!
	accessTok, err := a.GenerateTokenWithEmail(userID, wsID, models.RoleAdmin, "alice@acme.dev")
	require.NoError(t, err)
	_, err = a.VerifyMFAChallengeToken(accessTok)
	require.Error(t, err, "regular access token must not verify as mfa_challenge token")

	claims, err := a.VerifyMFAChallengeToken(challengeTok)
	require.NoError(t, err)
	require.Equal(t, userID, claims.UserID)
	require.Equal(t, wsID, claims.WorkspaceID)
	require.Equal(t, models.RoleAdmin, claims.Role)
	require.Equal(t, "alice@acme.dev", claims.Email)
}
