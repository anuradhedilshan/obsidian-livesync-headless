package sync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
)

const (
	prefixHidden        = "i:"
	prefixCustomisation = "ix:"
	prefixPluginLegacy  = "ps:"
	prefixObfuscated    = "f:"
	encryptedMetaPrefix = `/\:`
)

type encryptedMetaPayload struct {
	Path     string   `json:"path"`
	MTime    int64    `json:"mtime"`
	CTime    int64    `json:"ctime"`
	Size     int64    `json:"size"`
	Children []string `json:"children,omitempty"`
}

// NamespaceForPath returns ("note" | "hidden" | "customisation", prefix).
func NamespaceForPath(relPath string) (string, string) {
	if strings.HasPrefix(relPath, ".obsidian/") {
		return "customisation", prefixCustomisation
	}
	parts := strings.Split(relPath, "/")
	for _, p := range parts {
		if strings.HasPrefix(p, ".") {
			return "hidden", prefixHidden
		}
	}
	return "note", ""
}

// StripNamespacePrefix extracts the logical vault path and namespace from a LiveSync path/id.
func StripNamespacePrefix(rawPath string) (namespace string, relPath string) {
	p := strings.TrimPrefix(rawPath, "/")
	switch {
	case strings.HasPrefix(p, prefixCustomisation):
		return "customisation", strings.TrimPrefix(p, prefixCustomisation)
	case strings.HasPrefix(p, prefixHidden):
		return "hidden", strings.TrimPrefix(p, prefixHidden)
	case strings.HasPrefix(p, prefixPluginLegacy):
		return "customisation", strings.TrimPrefix(p, prefixPluginLegacy)
	default:
		return "note", p
	}
}

// PathToDocID converts a logical vault path into a LiveSync CouchDB/S3 document ID.
func PathToDocID(relPath string, cfg config.CryptoConfig) (string, error) {
	_, nsPrefix := NamespaceForPath(relPath)
	norm := crypto.NormalizePath(relPath, cfg.PathNormalizationVersion)
	if !cfg.HandleFilenameCaseSensitive {
		norm = strings.ToLower(norm)
	}
	full := nsPrefix + norm

	if cfg.UsePathObfuscation {
		if cfg.IDDerivationVersion == 1 && cfg.IDDerivationKey != "" {
			digest, err := crypto.DeriveDocIDV1(cfg.IDDerivationKey, full)
			if err != nil {
				return "", err
			}
			return nsPrefix + prefixObfuscated + digest, nil
		}
		sum := sha256.Sum256([]byte(cfg.Passphrase + ":" + full))
		return nsPrefix + prefixObfuscated + hex.EncodeToString(sum[:16]), nil
	}

	if strings.HasPrefix(full, "_") {
		return "/" + full, nil
	}
	return full, nil
}

// DecryptInternalMetaIfNeeded decrypts `/\:` HKDF metadata if present on i:/ix:/ps: docs.
func DecryptInternalMetaIfNeeded(rawPath string, cfg config.CryptoConfig, salt []byte) (*encryptedMetaPayload, bool, error) {
	if !strings.HasPrefix(rawPath, encryptedMetaPrefix) {
		return nil, false, nil
	}
	enc := strings.TrimPrefix(rawPath, encryptedMetaPrefix)
	plain, err := crypto.DecryptStringHKDF(enc, cfg.Passphrase, salt)
	if err != nil {
		return nil, true, err
	}
	var payload encryptedMetaPayload
	if err := json.Unmarshal([]byte(plain), &payload); err != nil {
		return nil, true, err
	}
	return &payload, true, nil
}
