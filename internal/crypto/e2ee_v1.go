package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/pbkdf2"
)

const V1EncryptedPrefix = "%"

func deriveKeyV1(passphrase string, salt []byte, autoCalcIterations bool) []byte {
	iterations := 100000
	if autoCalcIterations {
		passphraseLen := 15 - len([]rune(passphrase))
		pos := passphraseLen
		if pos < 0 {
			pos = 0
		}
		iterations = pos*1000 + 121 - passphraseLen
	}
	digest := sha256.Sum256([]byte(passphrase))
	return pbkdf2.Key(digest[:], salt, iterations, 32, sha256.New)
}

// EncryptBinaryV1 encrypts binary data using LiveSync V1/V2-legacy format: iv(16) | salt(16) | ciphertext+tag.
func EncryptBinaryV1(plain []byte, passphrase string, autoCalcIterations bool) ([]byte, error) {
	iv := make([]byte, 16)
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key := deriveKeyV1(passphrase, salt, autoCalcIterations)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, 16)
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, iv, plain, nil)
	out := make([]byte, 0, 32+len(sealed))
	out = append(out, iv...)
	out = append(out, salt...)
	out = append(out, sealed...)
	return out, nil
}

// DecryptBinaryV1 decrypts LiveSync V1 binary format: iv(16) | salt(16) | ciphertext+tag.
func DecryptBinaryV1(cipherData []byte, passphrase string, autoCalcIterations bool) ([]byte, error) {
	if len(cipherData) < 32 {
		return nil, errors.New("invalid V1 binary payload: too short")
	}
	iv := cipherData[:16]
	salt := cipherData[16:32]
	encrypted := cipherData[32:]
	key := deriveKeyV1(passphrase, salt, autoCalcIterations)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, 16)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, iv, encrypted, nil)
	if err != nil {
		return nil, fmt.Errorf("v1 aes-gcm decrypt: %w", err)
	}
	return plain, nil
}

// EncryptStringV1 encrypts a string in LiveSync legacy "%" format: "%" + ivHex(32) + saltHex(32) + base64(ciphertext).
func EncryptStringV1(plain, passphrase string, autoCalcIterations bool) (string, error) {
	bin, err := EncryptBinaryV1([]byte(plain), passphrase, autoCalcIterations)
	if err != nil {
		return "", err
	}
	ivHex := hex.EncodeToString(bin[:16])
	saltHex := hex.EncodeToString(bin[16:32])
	b64 := base64.StdEncoding.EncodeToString(bin[32:])
	return V1EncryptedPrefix + ivHex + saltHex + b64, nil
}

// DecryptStringV1 decrypts both "%<ivHex><saltHex><base64>" and legacy JSON array format.
func DecryptStringV1(enc, passphrase string, autoCalcIterations bool) (string, error) {
	if strings.HasPrefix(enc, V1EncryptedPrefix) {
		if len(enc) < 65 {
			return "", errors.New("invalid V1 string: too short")
		}
		iv, err := hex.DecodeString(enc[1:33])
		if err != nil {
			return "", fmt.Errorf("decode iv hex: %w", err)
		}
		salt, err := hex.DecodeString(enc[33:65])
		if err != nil {
			return "", fmt.Errorf("decode salt hex: %w", err)
		}
		cipherBytes, err := base64.StdEncoding.DecodeString(enc[65:])
		if err != nil {
			return "", fmt.Errorf("decode base64: %w", err)
		}
		key := deriveKeyV1(passphrase, salt, autoCalcIterations)
		block, err := aes.NewCipher(key)
		if err != nil {
			return "", err
		}
		gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
		if err != nil {
			return "", err
		}
		plain, err := gcm.Open(nil, iv, cipherBytes, nil)
		if err != nil {
			return "", fmt.Errorf("v1 string decrypt: %w", err)
		}
		return string(plain), nil
	}

	if strings.HasPrefix(enc, "[") && strings.HasSuffix(enc, "]") {
		var parts []string
		if err := json.Unmarshal([]byte(enc), &parts); err != nil || len(parts) != 3 {
			return "", errors.New("invalid V1 JSON array payload")
		}
		cipherBytes, err := base64.StdEncoding.DecodeString(parts[0])
		if err != nil {
			return "", err
		}
		iv, err := hex.DecodeString(parts[1])
		if err != nil {
			return "", err
		}
		salt, err := hex.DecodeString(parts[2])
		if err != nil {
			return "", err
		}
		key := deriveKeyV1(passphrase, salt, autoCalcIterations)
		block, err := aes.NewCipher(key)
		if err != nil {
			return "", err
		}
		gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
		if err != nil {
			return "", err
		}
		plain, err := gcm.Open(nil, iv, cipherBytes, nil)
		if err != nil {
			return "", err
		}
		var unquoted string
		if err := json.Unmarshal(plain, &unquoted); err != nil {
			return "", err
		}
		return unquoted, nil
	}

	return "", errors.New("unrecognized V1 encrypted format")
}
