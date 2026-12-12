package crypto

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/security/kms"
)

// Encryptor provides cryptographic encryption and decryption of secrets at rest.
type Encryptor struct {
	key            []byte
	kmsRouter      *kms.TenantKMSRouter
	fallbackRouter *kms.TenantKMSRouter
}

// NewEncryptor derives a 32-byte AES-256 key from a passphrase secret using SHA-256.
func NewEncryptor(secret string) (*Encryptor, error) {
	if secret == "" {
		return nil, errors.New("encryption secret cannot be empty")
	}
	hash := sha256.Sum256([]byte(secret))
	staticKMS, err := kms.NewStaticKeyKMS(hash[:], kms.PlatformFallbackKeyID)
	if err != nil {
		return nil, err
	}
	return &Encryptor{
		key:            hash[:],
		fallbackRouter: kms.NewTenantKMSRouter(nil, staticKMS, nil),
	}, nil
}

// WithTenantKMSRouter attaches a multi-tenant CMEK router for workspace-scoped envelope encryption.
func (e *Encryptor) WithTenantKMSRouter(router *kms.TenantKMSRouter) *Encryptor {
	if e != nil {
		e.kmsRouter = router
	}
	return e
}

// MasterKeyProvider builds a StaticKeyKMS MasterKeyProvider from this Encryptor's platform secret.
func (e *Encryptor) MasterKeyProvider() (kms.MasterKeyProvider, error) {
	if e == nil || len(e.key) != 32 {
		return nil, errors.New("encryptor key unconfigured")
	}
	return kms.NewStaticKeyKMS(e.key, kms.PlatformFallbackKeyID)
}

// EncryptForWorkspace seals plaintext using the workspace's active CMEK binding (or platform master fallback)
// bound with workspace_id + purpose into AES-GCM AAD.
func (e *Encryptor) EncryptForWorkspace(ctx context.Context, orgID, purpose, plaintext string) (string, error) {
	if e == nil {
		return "", errors.New("encryptor is nil")
	}
	wsID, parseErr := uuid.Parse(strings.TrimSpace(orgID))
	if parseErr != nil || wsID == uuid.Nil {
		if e.kmsRouter != nil {
			return "", errors.New("valid workspace UUID is required for tenant KMS encryption")
		}
		return e.Encrypt(plaintext)
	}
	router := e.kmsRouter
	if router == nil {
		router = e.fallbackRouter
	}
	return kms.EncryptWithTenantKMS(ctx, router, wsID, purpose, plaintext)
}

// DecryptForWorkspace unseals a tenant_kms_v1 envelope (failing closed on revoked/corrupted CMK
// or AAD mismatch) or falls back read-only to legacy "<nonce_hex>:<base64>" ciphertexts.
func (e *Encryptor) DecryptForWorkspace(ctx context.Context, orgID, purpose, encrypted string) (string, error) {
	if e == nil {
		return "", errors.New("encryptor is nil")
	}
	if kms.IsTenantKMSEnvelope(encrypted) {
		wsID, parseErr := uuid.Parse(strings.TrimSpace(orgID))
		if parseErr != nil || wsID == uuid.Nil {
			return "", errors.New("valid workspace UUID is required to decrypt tenant_kms_v1 ciphertext")
		}
		router := e.kmsRouter
		if router == nil {
			router = e.fallbackRouter
		}
		return kms.DecryptWithTenantKMS(ctx, router, wsID, purpose, encrypted)
	}
	return e.Decrypt(encrypted)
}

// Encrypt encrypts plaintext using AES-256-GCM with a random 12-byte nonce.
// Returns formatted string: "<nonce_hex>:<base64_ciphertext_and_tag>".
func (e *Encryptor) Encrypt(plaintext string) (string, error) {
	block, err := aes.NewCipher(e.key)
	if err != nil {
		return "", fmt.Errorf("failed creating aes cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("failed creating gcm: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("failed generating nonce: %w", err)
	}

	sealed := gcm.Seal(nil, nonce, []byte(plaintext), nil)
	return fmt.Sprintf("%s:%s", hex.EncodeToString(nonce), base64.StdEncoding.EncodeToString(sealed)), nil
}

// Decrypt unpacks and decrypts ciphertext formatted as "<nonce_or_iv_hex>:<base64_ciphertext>".
// Automatically detects and supports both modern AES-256-GCM and legacy AES-256-CBC.
func (e *Encryptor) Decrypt(encrypted string) (string, error) {
	if encrypted == "" {
		return "", errors.New("empty encrypted payload")
	}

	parts := strings.Split(encrypted, ":")
	if len(parts) != 2 {
		return "", errors.New("invalid encrypted data format; expected 'nonce_or_iv_hex:ciphertext_base64'")
	}

	ivOrNonce, err := hex.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("failed decoding hex IV/nonce: %w", err)
	}

	cipherBytes, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("failed decoding base64 ciphertext: %w", err)
	}

	block, err := aes.NewCipher(e.key)
	if err != nil {
		return "", fmt.Errorf("failed creating aes cipher: %w", err)
	}

	// Case 1: 12-byte GCM Nonce
	if len(ivOrNonce) == 12 {
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return "", fmt.Errorf("failed creating gcm: %w", err)
		}

		plain, err := gcm.Open(nil, ivOrNonce, cipherBytes, nil)
		if err != nil {
			return "", fmt.Errorf("failed decrypting gcm payload: %w", err)
		}
		return string(plain), nil
	}

	// Case 2: 16-byte CBC IV (Legacy Node.js crypto compatibility)
	if len(ivOrNonce) == aes.BlockSize {
		if len(cipherBytes)%aes.BlockSize != 0 {
			return "", errors.New("ciphertext is not a multiple of the block size")
		}

		mode := cipher.NewCBCDecrypter(block, ivOrNonce)
		plain := make([]byte, len(cipherBytes))
		mode.CryptBlocks(plain, cipherBytes)

		// PKCS#7 unpadding
		unpadded, err := pkcs7Unpad(plain, aes.BlockSize)
		if err != nil {
			return "", fmt.Errorf("pkcs7 unpadding error: %w", err)
		}
		return string(unpadded), nil
	}

	return "", fmt.Errorf("unsupported IV/nonce length: %d bytes", len(ivOrNonce))
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	length := len(data)
	if length == 0 || blockSize <= 0 || length%blockSize != 0 {
		return nil, errors.New("invalid padding size")
	}
	padLen := int(data[length-1])
	validLen := subtle.ConstantTimeLessOrEq(1, padLen) & subtle.ConstantTimeLessOrEq(padLen, blockSize) & subtle.ConstantTimeLessOrEq(padLen, length)
	mismatch := 0
	for i := 0; i < blockSize && i < length; i++ {
		idx := length - 1 - i
		inPad := subtle.ConstantTimeLessOrEq(i+1, padLen)
		byteEq := subtle.ConstantTimeByteEq(data[idx], byte(padLen))
		mismatch |= inPad & (byteEq ^ 1)
	}
	if validLen != 1 || mismatch != 0 {
		return nil, errors.New("invalid padding")
	}
	return data[:length-padLen], nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - (len(data) % blockSize)
	padText := bytes.Repeat([]byte{byte(padding)}, padding)
	return append(data, padText...)
}
