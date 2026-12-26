package solix

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
)

// ServerPublicKeyHex is the static uncompressed NIST P-256 public key used by
// Anker's passport/login endpoint for ECDH password encryption.
const ServerPublicKeyHex = "04c5c00c4f8d1197cc7c3167c52bf7acb054d722f0ef08dcd7e0883236e0d72a3868d9750cb47fa4619248f3d83f0f662671dadc6e2d31c2f41db0161651c7c076"

// EncryptLoginPassword generates an ephemeral NIST P-256 keypair, derives the
// 32-byte ECDH shared secret with Anker's server public key, and encrypts the
// account password using AES-256-CBC (IV = first 16 bytes of shared secret,
// PKCS#7 padding) encoded as Base64.
func EncryptLoginPassword(password string) (clientPubHex string, encryptedB64 string, err error) {
	privKey, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generate P-256 key: %w", err)
	}
	return encryptLoginPasswordWithKey(password, privKey, ServerPublicKeyHex)
}

func encryptLoginPasswordWithKey(password string, privKey *ecdh.PrivateKey, serverPubHex string) (string, string, error) {
	serverPubBytes, err := hex.DecodeString(serverPubHex)
	if err != nil {
		return "", "", fmt.Errorf("decode server public key hex: %w", err)
	}
	serverPubKey, err := ecdh.P256().NewPublicKey(serverPubBytes)
	if err != nil {
		return "", "", fmt.Errorf("parse server P-256 public key: %w", err)
	}
	sharedSecret, err := privKey.ECDH(serverPubKey)
	if err != nil {
		return "", "", fmt.Errorf("derive ECDH shared secret: %w", err)
	}
	if len(sharedSecret) != 32 {
		return "", "", fmt.Errorf("unexpected ECDH shared secret length %d", len(sharedSecret))
	}

	ciphertext, err := aesCBCEncrypt([]byte(password), sharedSecret, sharedSecret[:aes.BlockSize])
	if err != nil {
		return "", "", fmt.Errorf("encrypt password: %w", err)
	}

	clientPubHex := hex.EncodeToString(privKey.PublicKey().Bytes())
	return clientPubHex, base64.StdEncoding.EncodeToString(ciphertext), nil
}

func aesCBCEncrypt(plaintext, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)
	return ciphertext, nil
}

func aesCBCDecrypt(ciphertext, key, iv []byte) ([]byte, error) {
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid ciphertext length")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plaintext, ciphertext)
	return pkcs7Unpad(plaintext, aes.BlockSize)
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	if blockSize <= 0 || blockSize > 255 {
		panic(fmt.Sprintf("invalid PKCS#7 block size: %d", blockSize))
	}
	padLen := blockSize - (len(data) % blockSize)
	if padLen <= 0 || padLen > 255 {
		panic(fmt.Sprintf("invalid PKCS#7 pad length: %d", padLen))
	}
	padding := bytes.Repeat([]byte{byte(padLen)}, padLen)
	out := make([]byte, len(data)+padLen)
	copy(out, data)
	copy(out[len(data):], padding)
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padded data length")
	}
	padLen := int(data[len(data)-1])
	if padLen == 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("invalid PKCS#7 padding")
	}
	for _, b := range data[len(data)-padLen:] {
		if int(b) != padLen {
			return nil, errors.New("corrupt PKCS#7 padding")
		}
	}
	return data[:len(data)-padLen], nil
}

// ComputeGToken returns the lowercase hex MD5 digest of userID required by
// Anker's Gtoken HTTP header.
func ComputeGToken(userID string) string {
	sum := md5.Sum([]byte(userID))
	return hex.EncodeToString(sum[:])
}

// EncryptionHandler encapsulates optional Anker transport-layer payload
// encryption (openapi/oauth/key/exchange on HTTP 463). Keeping this behind an
// interface allows enabling payload encryption without modifying API callers.
type EncryptionHandler interface {
	Enabled() bool
	EncryptRequest(ctx context.Context, path string, body []byte) (out []byte, extraHeaders map[string]string, err error)
	DecryptResponse(ctx context.Context, path string, body []byte) ([]byte, error)
	HandleKeyExchange(ctx context.Context, exchangeFn func(ctx context.Context, clientPubKey []byte) (serverPubKey []byte, err error)) error
}

// NoopEncryptionHandler is the default pass-through handler used when Anker
// serves the 5 power_service/passport endpoints without HTTP 463 payload wrapping.
type NoopEncryptionHandler struct{}

func (NoopEncryptionHandler) Enabled() bool { return false }

func (NoopEncryptionHandler) EncryptRequest(_ context.Context, _ string, body []byte) ([]byte, map[string]string, error) {
	return body, nil, nil
}

func (NoopEncryptionHandler) DecryptResponse(_ context.Context, _ string, body []byte) ([]byte, error) {
	return body, nil
}

func (NoopEncryptionHandler) HandleKeyExchange(_ context.Context, _ func(context.Context, []byte) ([]byte, error)) error {
	return errors.New("HTTP 463 payload encryption required by Anker API, but EncryptionHandler is disabled")
}
