package kms

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"

	kms "cloud.google.com/go/kms/apiv1"
	kmspb "cloud.google.com/go/kms/apiv1/kmspb"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// Service provides KMS-backed encryption.
type Service struct {
	client  *kms.KeyManagementClient
	keyName string // Full KMS key resource name
	logger  *zap.Logger
}

// EncryptedPayload is stored in the database for KMS envelope-encrypted data.
type EncryptedPayload struct {
	EncryptedData string `json:"encrypted_data"` // Base64 AES-256-GCM ciphertext+tag
	EncryptedDEK  string `json:"encrypted_dek"`  // Base64 KMS-encrypted Data Encryption Key
	IV            string `json:"iv"`             // Base64 96-bit nonce
	KeyVersion    string `json:"key_version"`    // KMS key name used for DEK encryption
}

// New creates a new Cloud KMS service.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Service, error) {
	client, err := kms.NewKeyManagementClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating kms client: %w", err)
	}

	keyName := fmt.Sprintf(
		"projects/%s/locations/%s/keyRings/%s/cryptoKeys/%s",
		cfg.GCP.ProjectID, cfg.KMS.Location, cfg.KMS.KeyRingID, cfg.KMS.KeyID,
	)

	return &Service{client: client, keyName: keyName, logger: logger}, nil
}

// Encrypt encrypts a short plaintext directly with KMS (suitable for <64KB data).
func (s *Service) Encrypt(ctx context.Context, plaintext string) (string, error) {
	resp, err := s.client.Encrypt(ctx, &kmspb.EncryptRequest{
		Name:      s.keyName,
		Plaintext: []byte(plaintext),
	})
	if err != nil {
		return "", fmt.Errorf("kms encrypt: %w", err)
	}
	return base64.StdEncoding.EncodeToString(resp.Ciphertext), nil
}

// Decrypt decrypts a KMS-encrypted ciphertext.
func (s *Service) Decrypt(ctx context.Context, ciphertextBase64 string) (string, error) {
	ciphertext, err := base64.StdEncoding.DecodeString(ciphertextBase64)
	if err != nil {
		return "", fmt.Errorf("decoding ciphertext: %w", err)
	}

	resp, err := s.client.Decrypt(ctx, &kmspb.DecryptRequest{
		Name:       s.keyName,
		Ciphertext: ciphertext,
	})
	if err != nil {
		return "", fmt.Errorf("kms decrypt: %w", err)
	}
	return string(resp.Plaintext), nil
}

// EncryptPII uses envelope encryption for larger PII data:
//  1. Generate a random 256-bit Data Encryption Key (DEK)
//  2. Encrypt the data with DEK using AES-256-GCM (fast, local)
//  3. Encrypt the DEK with KMS (key wrapping — only one KMS call)
//  4. Store: {encryptedData, encryptedDEK, iv}
func (s *Service) EncryptPII(ctx context.Context, data map[string]string) (string, error) {
	// 1. Generate DEK
	dek := make([]byte, 32) // AES-256
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return "", fmt.Errorf("generating DEK: %w", err)
	}

	// 2. Encrypt data with DEK
	plaintext, err := json.Marshal(data)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(dek)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	iv := make([]byte, gcm.NonceSize()) // 12 bytes for GCM
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}

	ciphertext := gcm.Seal(nil, iv, plaintext, nil)

	// 3. Encrypt DEK with KMS
	kmsResp, err := s.client.Encrypt(ctx, &kmspb.EncryptRequest{
		Name:      s.keyName,
		Plaintext: dek,
	})
	if err != nil {
		return "", fmt.Errorf("encrypting DEK with KMS: %w", err)
	}

	// 4. Assemble payload
	payload := EncryptedPayload{
		EncryptedData: base64.StdEncoding.EncodeToString(ciphertext),
		EncryptedDEK:  base64.StdEncoding.EncodeToString(kmsResp.Ciphertext),
		IV:            base64.StdEncoding.EncodeToString(iv),
		KeyVersion:    s.keyName,
	}

	result, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	s.logger.Debug("PII data envelope-encrypted with KMS")
	return string(result), nil
}

// DecryptPII reverses envelope encryption.
func (s *Service) DecryptPII(ctx context.Context, payloadJSON string) (map[string]string, error) {
	var payload EncryptedPayload
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		return nil, fmt.Errorf("parsing encrypted payload: %w", err)
	}

	// 1. Decrypt DEK with KMS
	encDEK, _ := base64.StdEncoding.DecodeString(payload.EncryptedDEK)
	kmsResp, err := s.client.Decrypt(ctx, &kmspb.DecryptRequest{
		Name:       payload.KeyVersion,
		Ciphertext: encDEK,
	})
	if err != nil {
		return nil, fmt.Errorf("decrypting DEK: %w", err)
	}
	dek := kmsResp.Plaintext

	// 2. Decrypt data with DEK
	ciphertext, _ := base64.StdEncoding.DecodeString(payload.EncryptedData)
	iv, _ := base64.StdEncoding.DecodeString(payload.IV)

	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	plaintext, err := gcm.Open(nil, iv, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypting data: %w", err)
	}

	var result map[string]string
	return result, json.Unmarshal(plaintext, &result)
}

// Close shuts down the KMS client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
