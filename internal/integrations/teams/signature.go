package teams

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
)

// VerifyTeamsAuth checks authorization header or HMAC signature for incoming Teams bot invocations.
func VerifyTeamsAuth(secret string, authHeader string, body []byte) error {
	if strings.TrimSpace(secret) == "" {
		return fmt.Errorf("teams webhook secret is not configured")
	}

	if authHeader == "" {
		return fmt.Errorf("missing authorization header")
	}

	// 1. Bearer token matching (constant-time)
	if strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimPrefix(authHeader, "Bearer ")
		if subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1 {
			return nil
		}
	}

	// 2. HMAC-SHA256 signature format: "HMAC <sig>"
	if strings.HasPrefix(authHeader, "HMAC ") {
		sig := strings.TrimPrefix(authHeader, "HMAC ")
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		expected := hex.EncodeToString(mac.Sum(nil))
		if hmac.Equal([]byte(sig), []byte(expected)) {
			return nil
		}
	}

	// 3. Direct match (constant-time)
	if subtle.ConstantTimeCompare([]byte(authHeader), []byte(secret)) == 1 {
		return nil
	}

	return fmt.Errorf("teams authorization validation failed")
}
