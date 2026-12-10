package crypto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/cespare/xxhash/v2"
	"golang.org/x/crypto/pbkdf2"
	"golang.org/x/text/unicode/norm"
)

const (
	idSourceSalt       = "self-hosted-livesync:id-source:v1"
	idSourceIterations = 310000
	idDocContext       = "self-hosted-livesync:id-v1:document"
	idChunkKeyContext  = "self-hosted-livesync:id-v1:chunk-key:xxhash64"
	idChunkContext     = "self-hosted-livesync:id-v1:chunk:xxhash64"
)

// NormalizePath applies Unicode NFC normalization when pathNormalizationVersion >= 1.
func NormalizePath(p string, pathNormalizationVersion int) string {
	if pathNormalizationVersion >= 1 {
		return norm.NFC.String(p)
	}
	return p
}

// DeriveIDKey derives the 64-char lowercase hex key from a source passphrase/string (idDerivationVersion: 1).
func DeriveIDKey(source string) string {
	normalized := norm.NFC.String(source)
	key := pbkdf2.Key([]byte(normalized), []byte(idSourceSalt), idSourceIterations, 32, sha256.New)
	return hex.EncodeToString(key)
}

// DeriveDocIDV1 computes HMAC-SHA-256(key, "self-hosted-livesync:id-v1:document\x00" + canonicalPath).
func DeriveDocIDV1(keyHex, canonicalPath string) (string, error) {
	key, err := hex.DecodeString(strings.TrimPrefix(keyHex, "sls-id-v1:"))
	if err != nil {
		return "", fmt.Errorf("invalid id derivation key hex: %w", err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(idDocContext))
	mac.Write([]byte{0})
	mac.Write([]byte(canonicalPath))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// DeriveChunkIDV1 computes the keyed chunk digest for idDerivationVersion: 1 with xxHash64.
func DeriveChunkIDV1(keyHex, chunkText string) (string, error) {
	key, err := hex.DecodeString(strings.TrimPrefix(keyHex, "sls-id-v1:"))
	if err != nil {
		return "", fmt.Errorf("invalid id derivation key hex: %w", err)
	}
	kMac := hmac.New(sha256.New, key)
	kMac.Write([]byte(idChunkKeyContext))
	kChunk := kMac.Sum(nil)

	prehash := fmt.Sprintf("%016x", xxhash.Sum64String(chunkText))

	cMac := hmac.New(sha256.New, kChunk)
	cMac.Write([]byte(idChunkContext))
	cMac.Write([]byte{0})
	cMac.Write([]byte(prehash))
	return hex.EncodeToString(cMac.Sum(nil)), nil
}

// XXHash64Hex returns the 16-char lowercase hex xxHash64 of s (seed 0).
func XXHash64Hex(s string) string {
	return fmt.Sprintf("%016x", xxhash.Sum64String(s))
}
