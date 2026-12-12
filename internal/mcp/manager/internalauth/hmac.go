package internalauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderTimestamp = "X-ScanDrix-Internal-Ts"
	HeaderOrgID     = "X-ScanDrix-Internal-Org"
	HeaderSignature = "X-ScanDrix-Internal-Sig"
	maxClockSkewSec = 120
)

var (
	ErrMissingInternalSecret = errors.New("INTERNAL_MCP_MANAGER_SECRET is not configured")
	ErrUnauthorizedInternal  = errors.New("unauthorized internal service request")
)

func canonicalString(method, path, tsStr, orgID string) string {
	return strings.ToUpper(strings.TrimSpace(method)) + "\n" +
		strings.TrimSpace(path) + "\n" +
		strings.TrimSpace(tsStr) + "\n" +
		strings.TrimSpace(orgID)
}

func computeSignature(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

// SignRequest attaches timestamped HMAC-SHA256 internal service-to-service headers to req.
func SignRequest(req *http.Request, secret, orgID string, now time.Time) error {
	if req == nil || req.URL == nil {
		return errors.New("http request is required")
	}
	trimmedSecret := strings.TrimSpace(secret)
	if trimmedSecret == "" {
		return ErrMissingInternalSecret
	}
	trimmedOrg := strings.TrimSpace(orgID)
	if trimmedOrg == "" {
		return errors.New("organization ID is required for internal signing")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tsStr := strconv.FormatInt(now.UTC().Unix(), 10)
	sig := computeSignature(trimmedSecret, canonicalString(req.Method, req.URL.Path, tsStr, trimmedOrg))

	req.Header.Set(HeaderTimestamp, tsStr)
	req.Header.Set(HeaderOrgID, trimmedOrg)
	req.Header.Set(HeaderSignature, sig)
	return nil
}

// VerifyRequest validates internal service-to-service HMAC headers and returns the verified orgID.
// Fails closed if secret is empty, headers are missing, timestamp skew exceeds 120s, or signature mismatches.
func VerifyRequest(r *http.Request, secret string, now time.Time) (string, error) {
	trimmedSecret := strings.TrimSpace(secret)
	if trimmedSecret == "" {
		return "", ErrMissingInternalSecret
	}
	if r == nil || r.URL == nil {
		return "", ErrUnauthorizedInternal
	}
	tsStr := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
	orgID := strings.TrimSpace(r.Header.Get(HeaderOrgID))
	sig := strings.ToLower(strings.TrimSpace(r.Header.Get(HeaderSignature)))
	if tsStr == "" || orgID == "" || sig == "" {
		return "", ErrUnauthorizedInternal
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "", ErrUnauthorizedInternal
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	diff := now.UTC().Unix() - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > maxClockSkewSec {
		return "", ErrUnauthorizedInternal
	}
	expected := computeSignature(trimmedSecret, canonicalString(r.Method, r.URL.Path, tsStr, orgID))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return "", ErrUnauthorizedInternal
	}
	return orgID, nil
}
