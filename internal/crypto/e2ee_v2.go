package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/pbkdf2"
)

const (
	HKDFEncryptedPrefix       = "%="
	HKDFSaltedEncryptedPrefix = "%$"
	hkdfIVLength              = 12
	hkdfSaltLength            = 32
	pbkdf2SaltLength          = 32
	pbkdf2Iterations          = 310000
	aesKeyLength              = 32
)

var (
	masterKeyCacheMu sync.RWMutex
	masterKeyCache   = make(map[string][]byte)
)

// DeriveMasterKey derives the 32-byte PBKDF2-HMAC-SHA256 master key (cached by passphrase+salt).
func DeriveMasterKey(passphrase string, pbkdf2Salt []byte) ([]byte, error) {
	if len(pbkdf2Salt) == 0 {
		return nil, errors.New("pbkdf2 salt is empty")
	}
	cacheKey := passphrase + "-" + hex.EncodeToString(pbkdf2Salt)

	masterKeyCacheMu.RLock()
	if cached, ok := masterKeyCache[cacheKey]; ok {
		masterKeyCacheMu.RUnlock()
		return cached, nil
	}
	masterKeyCacheMu.RUnlock()

	key := pbkdf2.Key([]byte(passphrase), pbkdf2Salt, pbkdf2Iterations, aesKeyLength, sha256.New)

	masterKeyCacheMu.Lock()
	if len(masterKeyCache) > 32 {
		masterKeyCache = make(map[string][]byte)
	}
	masterKeyCache[cacheKey] = key
	masterKeyCacheMu.Unlock()

	return key, nil
}

// deriveHKDFChunkKey derives a 32-byte AES-GCM key from the master key and 32-byte session HKDF salt.
func deriveHKDFChunkKey(passphrase string, pbkdf2Salt, hkdfSalt []byte) ([]byte, error) {
	masterKey, err := DeriveMasterKey(passphrase, pbkdf2Salt)
	if err != nil {
		return nil, err
	}
	r := hkdf.New(sha256.New, masterKey, hkdfSalt, nil)
	chunkKey := make([]byte, aesKeyLength)
	if _, err := io.ReadFull(r, chunkKey); err != nil {
		return nil, fmt.Errorf("hkdf read: %w", err)
	}
	return chunkKey, nil
}

// EncryptBinaryHKDF encrypts plain bytes using LiveSync E2EE V2 (HKDF + AES-256-GCM).
// Output layout: iv(12) | hkdfSalt(32) | ciphertext+tag
func EncryptBinaryHKDF(plain []byte, passphrase string, pbkdf2Salt []byte) ([]byte, error) {
	hkdfSalt := make([]byte, hkdfSaltLength)
	if _, err := rand.Read(hkdfSalt); err != nil {
		return nil, err
	}
	iv := make([]byte, hkdfIVLength)
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	key, err := deriveHKDFChunkKey(passphrase, pbkdf2Salt, hkdfSalt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, iv, plain, nil)
	out := make([]byte, 0, hkdfIVLength+hkdfSaltLength+len(sealed))
	out = append(out, iv...)
	out = append(out, hkdfSalt...)
	out = append(out, sealed...)
	return out, nil
}

// DecryptBinaryHKDF decrypts LiveSync E2EE V2 binary payload: iv(12) | hkdfSalt(32) | ciphertext+tag.
func DecryptBinaryHKDF(cipherData []byte, passphrase string, pbkdf2Salt []byte) ([]byte, error) {
	if len(cipherData) < hkdfIVLength+hkdfSaltLength {
		return nil, errors.New("invalid HKDF binary payload: too short")
	}
	iv := cipherData[:hkdfIVLength]
	hkdfSalt := cipherData[hkdfIVLength : hkdfIVLength+hkdfSaltLength]
	encrypted := cipherData[hkdfIVLength+hkdfSaltLength:]

	key, err := deriveHKDFChunkKey(passphrase, pbkdf2Salt, hkdfSalt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, iv, encrypted, nil)
	if err != nil {
		return nil, fmt.Errorf("hkdf aes-gcm decrypt: %w", err)
	}
	return plain, nil
}

// EncryptStringHKDF encrypts a UTF-8 string and prefixes it with "%=".
func EncryptStringHKDF(plain, passphrase string, pbkdf2Salt []byte) (string, error) {
	bin, err := EncryptBinaryHKDF([]byte(plain), passphrase, pbkdf2Salt)
	if err != nil {
		return "", err
	}
	return HKDFEncryptedPrefix + base64.StdEncoding.EncodeToString(bin), nil
}

// DecryptStringHKDF decrypts a "%=..." encrypted string.
func DecryptStringHKDF(enc, passphrase string, pbkdf2Salt []byte) (string, error) {
	if !strings.HasPrefix(enc, HKDFEncryptedPrefix) {
		return "", fmt.Errorf("invalid HKDF string prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, HKDFEncryptedPrefix))
	if err != nil {
		return "", fmt.Errorf("base64 decode: %w", err)
	}
	plain, err := DecryptBinaryHKDF(raw, passphrase, pbkdf2Salt)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// DecryptEphemeralHKDF decrypts a "%$..." string containing pbkdf2Salt(32) | iv(12) | hkdfSalt(32) | ciphertext.
func DecryptEphemeralHKDF(enc, passphrase string) (string, error) {
	if !strings.HasPrefix(enc, HKDFSaltedEncryptedPrefix) {
		return "", fmt.Errorf("invalid ephemeral HKDF prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, HKDFSaltedEncryptedPrefix))
	if err != nil {
		return "", fmt.Errorf("base64 decode: %w", err)
	}
	if len(raw) < pbkdf2SaltLength+hkdfIVLength+hkdfSaltLength {
		return "", errors.New("invalid ephemeral HKDF payload: too short")
	}
	pbkdf2Salt := raw[:pbkdf2SaltLength]
	rest := raw[pbkdf2SaltLength:]
	plain, err := DecryptBinaryHKDF(rest, passphrase, pbkdf2Salt)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
