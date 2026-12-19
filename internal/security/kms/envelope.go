package kms

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// KMSEnvelopeEngine performs 2-tier envelope encryption combining KEK with ephemeral DEKs.
type KMSEnvelopeEngine struct {
	provider MasterKeyProvider
}

// NewKMSEnvelopeEngine initializes the envelope engine.
func NewKMSEnvelopeEngine(provider MasterKeyProvider) *KMSEnvelopeEngine {
	return &KMSEnvelopeEngine{
		provider: provider,
	}
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// Encrypt generates an ephemeral DEK, encrypts payload, and seals the DEK under KMS master key.
func (e *KMSEnvelopeEngine) Encrypt(ctx context.Context, keyID string, plaintext []byte) (*EncryptedEnvelope, error) {
	return e.EncryptWithAAD(ctx, keyID, plaintext, nil)
}

// EncryptWithAAD generates an ephemeral DEK, encrypts plaintext bound to AAD using AES-256-GCM,
// and seals the DEK under the configured KMS MasterKeyProvider.
func (e *KMSEnvelopeEngine) EncryptWithAAD(ctx context.Context, keyID string, plaintext, aad []byte) (*EncryptedEnvelope, error) {
	return e.EncryptWithAADAndContext(ctx, keyID, plaintext, aad, nil)
}

// EncryptWithAADAndContext generates an ephemeral DEK, encrypts plaintext bound to AES-GCM AAD,
// and seals the DEK using KMS EncryptionContext when supported by the MasterKeyProvider.
func (e *KMSEnvelopeEngine) EncryptWithAADAndContext(ctx context.Context, keyID string, plaintext, aad []byte, encCtx map[string]string) (*EncryptedEnvelope, error) {
	// 1. Generate 256-bit ephemeral Data Encryption Key (DEK)
	dek := make([]byte, 32)
	defer zeroBytes(dek)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return nil, fmt.Errorf("failed generating ephemeral DEK: %w", err)
	}

	// 2. Encrypt plaintext payload with ephemeral DEK using AES-256-GCM bound to AAD
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("failed creating cipher block: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed initializing GCM: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("failed generating nonce: %w", err)
	}

	ciphertext := gcm.Seal(nil, nonce, plaintext, aad)

	// 3. Encrypt the DEK using the KMS Master Key (KEK), binding EncryptionContext when available
	var encryptedDEK []byte
	var version int
	if ctxProv, ok := e.provider.(ContextualMasterKeyProvider); ok && len(encCtx) > 0 {
		encryptedDEK, version, err = ctxProv.EncryptWithContext(ctx, keyID, dek, encCtx)
	} else {
		encryptedDEK, version, err = e.provider.Encrypt(ctx, keyID, dek)
	}
	if err != nil {
		return nil, fmt.Errorf("failed encrypting DEK under master key: %w", err)
	}

	return &EncryptedEnvelope{
		KeyID:        keyID,
		KeyVersion:   version,
		EncryptedDEK: encryptedDEK,
		Ciphertext:   ciphertext,
		Nonce:        nonce,
		Algorithm:    "AES-256-GCM",
		CreatedAt:    time.Now().UTC(),
	}, nil
}

// Decrypt opens the envelope by decrypting the DEK with KMS and decrypting the payload.
func (e *KMSEnvelopeEngine) Decrypt(ctx context.Context, env *EncryptedEnvelope) ([]byte, error) {
	return e.DecryptWithAAD(ctx, env, nil)
}

// DecryptWithAAD opens the envelope by decrypting the DEK with KMS and verifying AES-GCM AAD.
func (e *KMSEnvelopeEngine) DecryptWithAAD(ctx context.Context, env *EncryptedEnvelope, aad []byte) ([]byte, error) {
	return e.DecryptWithAADAndContext(ctx, env, aad, nil)
}

// DecryptWithAADAndContext opens the envelope by decrypting the DEK with KMS EncryptionContext
// (when supported) and verifying AES-GCM AAD.
func (e *KMSEnvelopeEngine) DecryptWithAADAndContext(ctx context.Context, env *EncryptedEnvelope, aad []byte, encCtx map[string]string) ([]byte, error) {
	if env == nil {
		return nil, fmt.Errorf("envelope is nil")
	}

	// 1. Recover ephemeral DEK by decrypting under specified master key version + EncryptionContext
	var dek []byte
	var err error
	if ctxProv, ok := e.provider.(ContextualMasterKeyProvider); ok && len(encCtx) > 0 {
		dek, err = ctxProv.DecryptWithContext(ctx, env.KeyID, env.KeyVersion, env.EncryptedDEK, encCtx)
	} else {
		dek, err = e.provider.Decrypt(ctx, env.KeyID, env.KeyVersion, env.EncryptedDEK)
	}
	if err != nil {
		return nil, fmt.Errorf("failed decrypting DEK with KMS: %w", err)
	}
	defer zeroBytes(dek)

	// 2. Decrypt payload using recovered DEK and verify AAD
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("failed creating cipher block from DEK: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed initializing GCM: %w", err)
	}

	plaintext, err := gcm.Open(nil, env.Nonce, env.Ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("payload decryption/authentication failed: %w", err)
	}

	return plaintext, nil
}

// ReEncrypt updates an older envelope's DEK to the newest master key version without re-encrypting ciphertext.
func (e *KMSEnvelopeEngine) ReEncrypt(ctx context.Context, env *EncryptedEnvelope) (*EncryptedEnvelope, bool, error) {
	activeVersion, err := e.provider.GetActiveVersion(ctx, env.KeyID)
	if err != nil {
		return nil, false, err
	}

	if env.KeyVersion == activeVersion {
		return env, false, nil // Already at current active version
	}

	// Decrypt DEK with old version
	dek, err := e.provider.Decrypt(ctx, env.KeyID, env.KeyVersion, env.EncryptedDEK)
	if err != nil {
		return nil, false, fmt.Errorf("failed recovering DEK during re-encryption: %w", err)
	}
	defer zeroBytes(dek)

	// Re-encrypt DEK with active version
	newEncryptedDEK, newVersion, err := e.provider.Encrypt(ctx, env.KeyID, dek)
	if err != nil {
		return nil, false, fmt.Errorf("failed sealing DEK under new master key version: %w", err)
	}

	upgraded := &EncryptedEnvelope{
		Format:       env.Format,
		WorkspaceID:  env.WorkspaceID,
		RepositoryID: env.RepositoryID,
		Purpose:      env.Purpose,
		Provider:     env.Provider,
		KeyID:        env.KeyID,
		KeyVersion:   newVersion,
		EncryptedDEK: newEncryptedDEK,
		Ciphertext:   env.Ciphertext,
		Nonce:        env.Nonce,
		Algorithm:    env.Algorithm,
		CreatedAt:    env.CreatedAt,
	}

	return upgraded, true, nil
}

// EncryptString serializes a 2-tier encrypted envelope into a JSON string.
func (e *KMSEnvelopeEngine) EncryptString(ctx context.Context, keyID, plaintext string) (string, error) {
	env, err := e.Encrypt(ctx, keyID, []byte(plaintext))
	if err != nil {
		return "", err
	}
	bytes, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("failed marshaling envelope to json: %w", err)
	}
	return string(bytes), nil
}

// DecryptString deserializes and opens an envelope from a JSON string.
func (e *KMSEnvelopeEngine) DecryptString(ctx context.Context, envelopeJSON string) (string, error) {
	var env EncryptedEnvelope
	if err := json.Unmarshal([]byte(envelopeJSON), &env); err != nil {
		return "", fmt.Errorf("invalid envelope JSON format: %w", err)
	}
	decryptedBytes, err := e.Decrypt(ctx, &env)
	if err != nil {
		return "", err
	}
	return string(decryptedBytes), nil
}
