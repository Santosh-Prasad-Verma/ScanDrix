package auth

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

const (
	totpPeriodSeconds    = 30
	totpDigits           = 6
	totpDefaultSecretLen = 20 // 160-bit CSPRNG secret per RFC 4226 / RFC 6238
	totpSkewSteps        = 1
	mfaChallengeTTL      = 5 * time.Minute
	backupCodeAlphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	defaultBackupCount   = 8
)

var (
	ErrInvalidMFAChallenge = errors.New("invalid or expired MFA challenge token")
	ErrInvalidMFACode      = errors.New("invalid authenticator or backup recovery code")
)

// GenerateTOTPSecret generates a cryptographically random 160-bit Base32 TOTP secret (unpadded).
func GenerateTOTPSecret() (string, error) {
	buf := make([]byte, totpDefaultSecretLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate TOTP secret: %w", err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf), nil
}

// BuildTOTPURI constructs a standard otpauth:// URI compatible with 1Password, Google Authenticator, and Authy.
func BuildTOTPURI(issuer, accountEmail, secret string) string {
	iss := strings.TrimSpace(issuer)
	if iss == "" {
		iss = "ScanDrix"
	}
	acct := strings.TrimSpace(accountEmail)
	if acct == "" {
		acct = "user"
	}
	label := url.PathEscape(iss) + ":" + url.PathEscape(acct)
	q := url.Values{}
	q.Set("secret", strings.ToUpper(strings.TrimSpace(secret)))
	q.Set("issuer", iss)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprintf("%d", totpDigits))
	q.Set("period", fmt.Sprintf("%d", totpPeriodSeconds))
	return fmt.Sprintf("otpauth://totp/%s?%s", label, q.Encode())
}

// GenerateTOTPCode computes a 6-digit RFC 6238 TOTP code for the given secret and instant.
func GenerateTOTPCode(secret string, at time.Time) (string, error) {
	cleanSecret := strings.ToUpper(strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""), "="))
	if cleanSecret == "" {
		return "", errors.New("empty TOTP secret")
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(cleanSecret)
	if err != nil {
		return "", fmt.Errorf("decode base32 TOTP secret: %w", err)
	}
	counter := uint64(at.UTC().Unix() / totpPeriodSeconds)
	var counterBytes [8]byte
	binary.BigEndian.PutUint64(counterBytes[:], counter)

	mac := hmac.New(sha1.New, key)
	mac.Write(counterBytes[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	codeInt := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])

	otp := codeInt % 1_000_000
	return fmt.Sprintf("%06d", otp), nil
}

// VerifyTOTPCode verifies a 6-digit TOTP code across [-1, 0, +1] 30s time steps in constant time.
func VerifyTOTPCode(secret, code string, now time.Time) (bool, error) {
	ok, _, err := VerifyTOTPCodeWithStep(secret, code, now)
	return ok, err
}

// VerifyTOTPCodeWithStep verifies a 6-digit TOTP code across [-1, 0, +1] 30s time steps
// in constant time and returns the matched RFC 6238 counter step for single-use anti-replay tracking.
func VerifyTOTPCodeWithStep(secret, code string, now time.Time) (bool, int64, error) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(code), " ", ""), "-", "")
	if len(normalized) != totpDigits {
		return false, 0, nil
	}
	for i := 0; i < len(normalized); i++ {
		if normalized[i] < '0' || normalized[i] > '9' {
			return false, 0, nil
		}
	}

	baseStep := now.UTC().Unix() / totpPeriodSeconds
	matched := 0
	var matchedStep int64
	for offset := -totpSkewSteps; offset <= totpSkewSteps; offset++ {
		candidate, err := GenerateTOTPCode(secret, now.Add(time.Duration(offset*totpPeriodSeconds)*time.Second))
		if err != nil {
			return false, 0, err
		}
		isMatch := subtle.ConstantTimeCompare([]byte(normalized), []byte(candidate))
		matched |= isMatch
		if isMatch == 1 {
			matchedStep = baseStep + int64(offset)
		}
	}
	return matched == 1, matchedStep, nil
}

// GenerateBackupCodes generates n single-use recovery codes (XXXX-XXXX) and their SHA-256 hex digests.
func GenerateBackupCodes(n int) (plaintext []string, hashed []string, err error) {
	if n <= 0 {
		n = defaultBackupCount
	}
	plaintext = make([]string, 0, n)
	hashed = make([]string, 0, n)
	alphaLen := big.NewInt(int64(len(backupCodeAlphabet)))

	for i := 0; i < n; i++ {
		raw := make([]byte, 8)
		for j := range raw {
			idx, randErr := rand.Int(rand.Reader, alphaLen)
			if randErr != nil {
				return nil, nil, fmt.Errorf("generate backup code: %w", randErr)
			}
			raw[j] = backupCodeAlphabet[idx.Int64()]
		}
		formatted := string(raw[:4]) + "-" + string(raw[4:])
		plaintext = append(plaintext, formatted)
		hashed = append(hashed, HashBackupCode(formatted))
	}
	return plaintext, hashed, nil
}

// HashBackupCode normalizes a recovery code (uppercase alphanumeric) and returns its SHA-256 hex digest.
func HashBackupCode(code string) string {
	normalized := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(code), "-", ""), " ", ""))
	sum := sha256.Sum256([]byte("scandrix-backup-v1:" + normalized))
	return hex.EncodeToString(sum[:])
}

// VerifyAndConsumeBackupCode checks code against stored SHA-256 digests and removes the consumed code.
func VerifyAndConsumeBackupCode(code string, storedHashes []string) ([]string, bool) {
	if strings.TrimSpace(code) == "" || len(storedHashes) == 0 {
		return storedHashes, false
	}
	target := HashBackupCode(code)
	matchIdx := -1
	for i, h := range storedHashes {
		if len(h) == len(target) && subtle.ConstantTimeCompare([]byte(h), []byte(target)) == 1 {
			if matchIdx == -1 {
				matchIdx = i
			}
		}
	}
	if matchIdx < 0 {
		return storedHashes, false
	}
	remaining := make([]string, 0, len(storedHashes)-1)
	remaining = append(remaining, storedHashes[:matchIdx]...)
	remaining = append(remaining, storedHashes[matchIdx+1:]...)
	return remaining, true
}

type mfaChallengeClaims struct {
	TokenClaims
	TokenType string `json:"token_type"`
}

func (a *Authenticator) deriveMFAChallengeEd25519Key() ed25519.PrivateKey {
	base := a.jwtSecret
	if len(base) == 0 && len(a.signingKey) >= ed25519.SeedSize {
		base = a.signingKey.Seed()
	}
	return DeriveEd25519KeyFromSecret(base, "scandrix-mfa-challenge-ed25519-v2")
}

// GenerateMFAChallengeToken mints a short-lived (5m) single-purpose EdDSA JWT proving step-1 password verification
// so the client can complete step-2 TOTP/backup verification without retaining the password.
func (a *Authenticator) GenerateMFAChallengeToken(userID, wsID uuid.UUID, role models.UserRole, email string) (string, error) {
	if userID == uuid.Nil {
		return "", errors.New("userID is required")
	}
	priv := a.deriveMFAChallengeEd25519Key()
	pub := priv.Public().(ed25519.PublicKey)
	hdrBytes, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}{
		Alg: "EdDSA",
		Typ: "JWT",
		Kid: ComputeEd25519KID(pub),
	})
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	headerB64 := base64.RawURLEncoding.EncodeToString(hdrBytes)
	claims := mfaChallengeClaims{
		TokenClaims: TokenClaims{
			UserID:      userID,
			WorkspaceID: wsID,
			Role:        role,
			Email:       strings.TrimSpace(email),
			JTI:         uuid.NewString(),
			IssuedAt:    now.Unix(),
			ExpiresAt:   now.Add(mfaChallengeTTL).Unix(),
			NotBefore:   now.Unix(),
		},
		TokenType: "mfa_challenge",
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadBytes)
	unsigned := headerB64 + "." + payloadB64

	sig := ed25519.Sign(priv, []byte(unsigned))
	sigB64 := base64.RawURLEncoding.EncodeToString(sig)
	return unsigned + "." + sigB64, nil
}

// VerifyMFAChallengeToken validates an MFA challenge JWT using domain-separated EdDSA verification.
func (a *Authenticator) VerifyMFAChallengeToken(tokenString string) (*TokenClaims, error) {
	parts := strings.Split(strings.TrimSpace(tokenString), ".")
	if len(parts) != 3 {
		return nil, ErrInvalidMFAChallenge
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrInvalidMFAChallenge
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "EdDSA" {
		return nil, ErrInvalidMFAChallenge
	}

	priv := a.deriveMFAChallengeEd25519Key()
	pub := priv.Public().(ed25519.PublicKey)
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, ErrInvalidMFAChallenge
	}
	unsigned := parts[0] + "." + parts[1]
	if !ed25519.Verify(pub, []byte(unsigned), sig) {
		return nil, ErrInvalidMFAChallenge
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrInvalidMFAChallenge
	}
	var claims mfaChallengeClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, ErrInvalidMFAChallenge
	}
	if claims.TokenType != "mfa_challenge" || claims.UserID == uuid.Nil {
		return nil, ErrInvalidMFAChallenge
	}
	nowUnix := time.Now().UTC().Unix()
	if claims.ExpiresAt <= nowUnix {
		return nil, ErrInvalidMFAChallenge
	}
	if claims.NotBefore > nowUnix+5 {
		return nil, ErrInvalidMFAChallenge
	}
	return &claims.TokenClaims, nil
}
