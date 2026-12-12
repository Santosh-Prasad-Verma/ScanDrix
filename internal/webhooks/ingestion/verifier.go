package ingestion

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"strings"
)

// WebhookVerifier cryptographically checks authenticity of inbound webhook HTTP requests.
type WebhookVerifier struct{}

// NewWebhookVerifier initializes the verifier.
func NewWebhookVerifier() *WebhookVerifier {
	return &WebhookVerifier{}
}

// VerifyGitHub validates the X-Hub-Signature-256 HMAC-SHA256 header.
func (v *WebhookVerifier) VerifyGitHub(signatureHeader string, body []byte, secret string) bool {
	if secret == "" {
		return false
	}
	if !strings.HasPrefix(signatureHeader, "sha256=") {
		return false
	}

	sigHex := strings.TrimPrefix(signatureHeader, "sha256=")
	expectedSig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	calculatedSig := mac.Sum(nil)

	return hmac.Equal(expectedSig, calculatedSig)
}

// VerifyGitLab validates the X-Gitlab-Token header using SHA-256 constant-time comparison.
func (v *WebhookVerifier) VerifyGitLab(tokenHeader, expectedToken string) bool {
	if expectedToken == "" || tokenHeader == "" {
		return false
	}
	hdrSum := sha256.Sum256([]byte(tokenHeader))
	expSum := sha256.Sum256([]byte(expectedToken))
	return subtle.ConstantTimeCompare(hdrSum[:], expSum[:]) == 1
}

// VerifyForgejo validates the X-Gitea-Signature HMAC-SHA256 header.
func (v *WebhookVerifier) VerifyForgejo(signatureHeader string, body []byte, secret string) bool {
	if secret == "" || signatureHeader == "" {
		return false
	}

	sigHex := strings.TrimPrefix(signatureHeader, "sha256=")
	expectedSig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	calculatedSig := mac.Sum(nil)

	return hmac.Equal(expectedSig, calculatedSig)
}

// VerifyBitbucket validates the X-Hub-Signature HMAC-SHA256 header for Bitbucket.
func (v *WebhookVerifier) VerifyBitbucket(signatureHeader string, body []byte, secret string) bool {
	if secret == "" || signatureHeader == "" {
		return false
	}

	sigHex := strings.TrimPrefix(signatureHeader, "sha256=")
	expectedSig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	calculatedSig := mac.Sum(nil)

	return hmac.Equal(expectedSig, calculatedSig)
}

// VerifyAzureDevOps validates the Authorization header using SHA-256 constant-time comparison.
func (v *WebhookVerifier) VerifyAzureDevOps(authHeader, expectedToken string) bool {
	if expectedToken == "" || authHeader == "" {
		return false
	}
	cleanHeader := strings.TrimPrefix(authHeader, "Bearer ")
	cleanHeader = strings.TrimPrefix(cleanHeader, "Basic ")
	hdrSum := sha256.Sum256([]byte(cleanHeader))
	expSum := sha256.Sum256([]byte(expectedToken))
	return subtle.ConstantTimeCompare(hdrSum[:], expSum[:]) == 1
}

// VerifyAzureWebhookToken decrypts encryptedToken (AEAD GCM or legacy CBC) and compares
// against expectedPlainToken in constant time to prevent oracle and timing side channels.
func (v *WebhookVerifier) VerifyAzureWebhookToken(encryptedToken, hexSecret, expectedPlainToken string) bool {
	if encryptedToken == "" || hexSecret == "" || expectedPlainToken == "" {
		return false
	}
	key, err := hex.DecodeString(hexSecret)
	if err != nil || len(key) != 32 {
		return false
	}
	if strings.HasPrefix(encryptedToken, "gcm:") {
		parts := strings.Split(strings.TrimPrefix(encryptedToken, "gcm:"), ":")
		if len(parts) != 2 {
			return false
		}
		nonce, nErr := hex.DecodeString(parts[0])
		sealed, cErr := hex.DecodeString(parts[1])
		if nErr != nil || cErr != nil {
			return false
		}
		block, bErr := aes.NewCipher(key)
		if bErr != nil {
			return false
		}
		gcm, gErr := cipher.NewGCM(block)
		if gErr != nil || len(nonce) != gcm.NonceSize() {
			return false
		}
		decrypted, oErr := gcm.Open(nil, nonce, sealed, nil)
		if oErr != nil {
			return false
		}
		return subtle.ConstantTimeCompare(decrypted, []byte(expectedPlainToken)) == 1
	}

	parts := strings.Split(encryptedToken, ":")
	if len(parts) != 2 {
		return false
	}
	iv, err := hex.DecodeString(parts[0])
	if err != nil || len(iv) != 16 {
		return false
	}
	cipherBytes, err := hex.DecodeString(parts[1])
	if err != nil || len(cipherBytes) == 0 || len(cipherBytes)%16 != 0 {
		return false
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return false
	}
	decrypted := make([]byte, len(cipherBytes))
	mode := cipher.NewCBCDecrypter(block, iv)
	mode.CryptBlocks(decrypted, cipherBytes)

	unpadded, err := pkcs7Unpad(decrypted, 16)
	if err != nil {
		return false
	}

	return subtle.ConstantTimeCompare(unpadded, []byte(expectedPlainToken)) == 1
}

// VerifyBilling validates the HMAC-SHA256 signature against the raw webhook body.
func (v *WebhookVerifier) VerifyBilling(signatureHeader string, rawBody []byte, secret string) bool {
	if secret == "" || signatureHeader == "" || len(rawBody) == 0 {
		return false
	}
	cleanSig := strings.TrimSpace(signatureHeader)
	expectedSig, err := hex.DecodeString(cleanSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(rawBody)
	calculatedSig := mac.Sum(nil)

	return hmac.Equal(expectedSig, calculatedSig)
}

// GenerateAzureWebhookToken generates an authenticated AES-256-GCM encrypted token for Azure DevOps webhooks.
func GenerateAzureWebhookToken(plainToken, hexSecret string) (string, error) {
	if plainToken == "" {
		return "", errors.New("plainToken cannot be empty")
	}
	key, err := hex.DecodeString(hexSecret)
	if err != nil || len(key) != 32 {
		return "", errors.New("hexSecret must be 32 bytes in hexadecimal")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, nonce, []byte(plainToken), nil)
	return "gcm:" + hex.EncodeToString(nonce) + ":" + hex.EncodeToString(sealed), nil
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || blockSize <= 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padding")
	}
	padLen := int(data[len(data)-1])
	validLen := subtle.ConstantTimeLessOrEq(1, padLen) & subtle.ConstantTimeLessOrEq(padLen, blockSize) & subtle.ConstantTimeLessOrEq(padLen, len(data))
	mismatch := 0
	for i := 0; i < blockSize && i < len(data); i++ {
		idx := len(data) - 1 - i
		inPad := subtle.ConstantTimeLessOrEq(i+1, padLen)
		byteEq := subtle.ConstantTimeByteEq(data[idx], byte(padLen))
		mismatch |= inPad & (byteEq ^ 1)
	}
	if validLen != 1 || mismatch != 0 {
		return nil, errors.New("invalid padding")
	}
	return data[:len(data)-padLen], nil
}
