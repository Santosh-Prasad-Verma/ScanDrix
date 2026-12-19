package discord

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderDiscordSignature = "X-Signature-Ed25519"
	HeaderDiscordTimestamp = "X-Signature-Timestamp"
)

// VerifyDiscordSignature enforces Ed25519 signature verification over timestamp + raw request body
// with a 5-minute replay window (fail-closed if DISCORD_PUBLIC_KEY is unset or malformed).
func VerifyDiscordSignature(publicKeyHex string, headers http.Header, body []byte) error {
	pubHex := strings.TrimSpace(publicKeyHex)
	if pubHex == "" {
		return fmt.Errorf("discord public key is not configured")
	}
	pubBytes, err := hex.DecodeString(pubHex)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid discord ed25519 public key")
	}

	sigHex := headers.Get(HeaderDiscordSignature)
	if sigHex == "" {
		sigHex = headers.Get(strings.ToLower(HeaderDiscordSignature))
	}
	tsStr := headers.Get(HeaderDiscordTimestamp)
	if tsStr == "" {
		tsStr = headers.Get(strings.ToLower(HeaderDiscordTimestamp))
	}
	if sigHex == "" || tsStr == "" {
		return fmt.Errorf("missing discord signature or timestamp headers")
	}

	ts, pErr := strconv.ParseInt(strings.TrimSpace(tsStr), 10, 64)
	if pErr != nil {
		return fmt.Errorf("invalid discord signature timestamp")
	}
	skew := time.Now().UTC().Unix() - ts
	if skew < -300 || skew > 300 {
		return fmt.Errorf("discord signature timestamp expired (%d seconds skew)", skew)
	}

	sigBytes, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return fmt.Errorf("invalid discord ed25519 signature format")
	}

	msg := make([]byte, len(tsStr)+len(body))
	copy(msg, tsStr)
	copy(msg[len(tsStr):], body)
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), msg, sigBytes) {
		return fmt.Errorf("discord ed25519 signature verification failed")
	}
	return nil
}
