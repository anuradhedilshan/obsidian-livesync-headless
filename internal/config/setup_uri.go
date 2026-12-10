package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
)

const setupURIBase = "obsidian://setuplivesync?settings="

// setupURISettings mirrors the JSON keys exported by Obsidian LiveSync's Setup URI.
type setupURISettings struct {
	RemoteType                  any    `json:"remoteType"`
	Endpoint                    string `json:"endpoint"`
	Region                      string `json:"region"`
	Bucket                      string `json:"bucket"`
	BucketPrefix                string `json:"bucketPrefix"`
	AccessKey                   string `json:"accessKey"`
	SecretKey                   string `json:"secretKey"`
	ForcePathStyle              bool   `json:"forcePathStyle"`
	Encrypt                     bool   `json:"encrypt"`
	Passphrase                  string `json:"passphrase"`
	E2EEAlgorithm               string `json:"E2EEAlgorithm"`
	UseDynamicIterationCount    bool   `json:"useDynamicIterationCount"`
	EnableCompression           bool   `json:"enableCompression"`
	UsePathObfuscation          bool   `json:"usePathObfuscation"`
	EncryptInternalMetadata     bool   `json:"encryptInternalMetadata"`
	IDDerivationVersion         int    `json:"idDerivationVersion"`
	IDDerivationKey             string `json:"idDerivationKey"`
	PathNormalizationVersion    int    `json:"pathNormalizationVersion"`
	HandleFilenameCaseSensitive bool   `json:"handleFilenameCaseSensitive"`
	CustomChunkSize             int    `json:"customChunkSize"`
	MinimumChunkSize            int    `json:"minimumChunkSize"`
	HashAlg                     string `json:"hashAlg"`
	SyncInternalFiles           bool   `json:"syncInternalFiles"`
	UsePluginSync               bool   `json:"usePluginSync"`
	UsePluginSyncV2             bool   `json:"usePluginSyncV2"`
}

// DecodeSetupURI decodes an obsidian://setuplivesync?settings=... URI using uriPassphrase
// and applies the extracted S3/R2, crypto, and chunking settings onto cfg.
func DecodeSetupURI(uri, uriPassphrase string, cfg *Config) error {
	if !strings.HasPrefix(uri, setupURIBase) {
		return fmt.Errorf("invalid setup URI: must start with %q", setupURIBase)
	}
	encoded := strings.TrimPrefix(uri, setupURIBase)
	encrypted, err := url.QueryUnescape(encoded)
	if err != nil {
		return fmt.Errorf("unescape setup URI: %w", err)
	}

	var plainJSON string
	trimmed := strings.TrimSpace(encrypted)
	switch {
	case strings.HasPrefix(trimmed, "{"):
		plainJSON = trimmed
	case isPlainBase64JSON(trimmed):
		plainJSON, _ = decodeBase64JSON(trimmed)
	case strings.HasPrefix(encrypted, crypto.HKDFSaltedEncryptedPrefix):
		// Try persistent passphrase first, then current and adjacent 7-day UTC ephemeral windows.
		if p, err1 := crypto.DecryptEphemeralHKDF(encrypted, uriPassphrase); err1 == nil {
			plainJSON = p
		} else {
			now := time.Now().UTC()
			decrypted := ""
			ok := false
			for _, offset := range []time.Duration{0, -7 * 24 * time.Hour, 7 * 24 * time.Hour} {
				ephemeralPass := ephemeralSetupURIPassphrase(uriPassphrase, now.Add(offset))
				if p2, err2 := crypto.DecryptEphemeralHKDF(encrypted, ephemeralPass); err2 == nil {
					decrypted = p2
					ok = true
					break
				}
			}
			if !ok {
				return fmt.Errorf("decrypt setup URI (persistent & time-bound): %w", err1)
			}
			plainJSON = decrypted
		}
	case strings.HasPrefix(encrypted, crypto.HKDFEncryptedPrefix):
		return errors.New("unsalted HKDF setup URI requires PBKDF2 salt; use %$ or V1 setup URI")
	default:
		p, err := crypto.DecryptStringV1(encrypted, uriPassphrase, true)
		if err != nil {
			p2, err2 := crypto.DecryptStringV1(encrypted, uriPassphrase, false)
			if err2 != nil {
				return fmt.Errorf("decrypt V1 setup URI: %w", err)
			}
			p = p2
		}
		plainJSON = p
	}

	var s setupURISettings
	if err := json.Unmarshal([]byte(plainJSON), &s); err != nil {
		return fmt.Errorf("parse setup URI JSON: %w", err)
	}

	if s.Endpoint != "" {
		cfg.S3.Endpoint = s.Endpoint
	}
	if s.Region != "" {
		cfg.S3.Region = s.Region
	}
	if s.Bucket != "" {
		cfg.S3.Bucket = s.Bucket
	}
	if s.BucketPrefix != "" {
		cfg.S3.Prefix = s.BucketPrefix
	}
	if s.AccessKey != "" {
		cfg.S3.AccessKey = s.AccessKey
	}
	if s.SecretKey != "" {
		cfg.S3.SecretKey = s.SecretKey
	}
	cfg.S3.ForcePathStyle = s.ForcePathStyle

	cfg.Crypto.Encrypt = s.Encrypt
	if s.Passphrase != "" {
		cfg.Crypto.Passphrase = s.Passphrase
	}
	if s.E2EEAlgorithm != "" {
		cfg.Crypto.E2EEAlgorithm = strings.ToLower(s.E2EEAlgorithm)
	}
	cfg.Crypto.UseDynamicIterationCount = s.UseDynamicIterationCount
	cfg.Crypto.EnableCompression = s.EnableCompression
	cfg.Crypto.UsePathObfuscation = s.UsePathObfuscation
	cfg.Crypto.EncryptInternalMetadata = s.EncryptInternalMetadata
	cfg.Crypto.IDDerivationVersion = s.IDDerivationVersion
	if s.IDDerivationKey != "" {
		cfg.Crypto.IDDerivationKey = s.IDDerivationKey
	}
	if s.PathNormalizationVersion > 0 {
		cfg.Crypto.PathNormalizationVersion = s.PathNormalizationVersion
	}
	cfg.Crypto.HandleFilenameCaseSensitive = s.HandleFilenameCaseSensitive
	if s.CustomChunkSize > 0 {
		cfg.Crypto.CustomChunkSize = s.CustomChunkSize
	}
	if s.MinimumChunkSize > 0 {
		cfg.Crypto.MinimumChunkSize = s.MinimumChunkSize
	}
	if s.HashAlg != "" {
		cfg.Crypto.HashAlg = s.HashAlg
	}
	cfg.Sync.SyncHiddenFiles = s.SyncInternalFiles
	cfg.Sync.SyncCustomisations = s.UsePluginSync || s.UsePluginSyncV2
	return nil
}

func ephemeralSetupURIPassphrase(passphrase string, now time.Time) string {
	const sevenDaysMs = int64(604800000)
	window := now.UnixMilli() / sevenDaysMs
	return ephemeralSetupURIPassphraseForWindow(passphrase, window)
}

func ephemeralSetupURIPassphraseForWindow(passphrase string, window int64) string {
	hmacKey := sha256.Sum256([]byte(passphrase))
	context := fmt.Sprintf(`["livesync/setup-uri","tb1","ephemeral",%d]`, window)
	mac := hmac.New(sha256.New, hmacKey[:])
	_, _ = mac.Write([]byte(context))
	return hex.EncodeToString(mac.Sum(nil))
}

func isPlainBase64JSON(s string) bool {
	_, ok := decodeBase64JSON(s)
	return ok
}

func decodeBase64JSON(s string) (string, bool) {
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		b, err := enc.DecodeString(s)
		if err != nil {
			continue
		}
		dec := strings.TrimSpace(string(b))
		if strings.HasPrefix(dec, "{") && json.Valid([]byte(dec)) {
			return dec, true
		}
	}
	return "", false
}
