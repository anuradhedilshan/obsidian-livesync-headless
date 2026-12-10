package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// SyncSequence defines the ordering of pull and push operations.
type SyncSequence string

const (
	SequencePullThenPush SyncSequence = "pull-then-push"
	SequencePushThenPull SyncSequence = "push-then-pull"
	SequencePullOnly     SyncSequence = "pull-only"
	SequencePushOnly     SyncSequence = "push-only"
)

// ConflictPolicy defines how concurrent conflicting edits are handled.
type ConflictPolicy string

const (
	ConflictAutoMerge   ConflictPolicy = "auto-merge"
	ConflictKeepBoth    ConflictPolicy = "keep-both"
	ConflictRemoteWins  ConflictPolicy = "remote-wins"
	ConflictLocalWins   ConflictPolicy = "local-wins"
)

// S3Config holds S3-compatible object storage settings (Cloudflare R2, MinIO, AWS S3).
type S3Config struct {
	Endpoint       string            `yaml:"endpoint" json:"endpoint"`
	Region         string            `yaml:"region" json:"region"`
	Bucket         string            `yaml:"bucket" json:"bucket"`
	Prefix         string            `yaml:"prefix" json:"prefix"`
	AccessKey      string            `yaml:"access_key" json:"access_key"`
	SecretKey      string            `yaml:"secret_key" json:"secret_key"`
	ForcePathStyle bool              `yaml:"force_path_style" json:"force_path_style"`
	CustomHeaders  map[string]string `yaml:"custom_headers,omitempty" json:"custom_headers,omitempty"`
}

// CryptoConfig holds LiveSync E2EE, compression, path obfuscation, and chunking settings.
type CryptoConfig struct {
	Encrypt                     bool   `yaml:"encrypt" json:"encrypt"`
	Passphrase                  string `yaml:"passphrase" json:"passphrase"`
	E2EEAlgorithm               string `yaml:"e2ee_algorithm" json:"e2ee_algorithm"` // "v2" (HKDF) or "v1"
	UseDynamicIterationCount    bool   `yaml:"use_dynamic_iteration_count" json:"use_dynamic_iteration_count"`
	EnableCompression           bool   `yaml:"enable_compression" json:"enable_compression"`
	UsePathObfuscation          bool   `yaml:"use_path_obfuscation" json:"use_path_obfuscation"`
	EncryptInternalMetadata     bool   `yaml:"encrypt_internal_metadata" json:"encrypt_internal_metadata"`
	IDDerivationVersion         int    `yaml:"id_derivation_version" json:"id_derivation_version"`
	IDDerivationKey             string `yaml:"id_derivation_key" json:"id_derivation_key"`
	PathNormalizationVersion    int    `yaml:"path_normalization_version" json:"path_normalization_version"`
	HandleFilenameCaseSensitive bool   `yaml:"handle_filename_case_sensitive" json:"handle_filename_case_sensitive"`
	CustomChunkSize             int    `yaml:"custom_chunk_size" json:"custom_chunk_size"`
	MinimumChunkSize            int    `yaml:"minimum_chunk_size" json:"minimum_chunk_size"`
	HashAlg                     string `yaml:"hash_alg" json:"hash_alg"` // "xxhash64"
}

// SyncConfig holds pull/push sequencing, time intervals, event triggers, and filters.
type SyncConfig struct {
	Sequence           SyncSequence   `yaml:"sequence" json:"sequence"`
	PullInterval       time.Duration  `yaml:"pull_interval" json:"pull_interval"`
	PushInterval       time.Duration  `yaml:"push_interval" json:"push_interval"`
	WatchFS            bool           `yaml:"watch_fs" json:"watch_fs"`
	PushOnFSEvent      bool           `yaml:"push_on_fs_event" json:"push_on_fs_event"`
	PushOnMCPWrite     bool           `yaml:"push_on_mcp_write" json:"push_on_mcp_write"`
	PullBeforeMCPRead  bool           `yaml:"pull_before_mcp_read" json:"pull_before_mcp_read"`
	Debounce           time.Duration  `yaml:"debounce" json:"debounce"`
	ConflictPolicy     ConflictPolicy `yaml:"conflict_policy" json:"conflict_policy"`
	SyncHiddenFiles    bool           `yaml:"sync_hidden_files" json:"sync_hidden_files"`
	SyncCustomisations bool           `yaml:"sync_customisations" json:"sync_customisations"`
}

// MCPConfig holds settings for the built-in MCP server.
type MCPConfig struct {
	Enabled          bool   `yaml:"enabled" json:"enabled"`
	Addr             string `yaml:"addr" json:"addr"`
	AuthToken        string `yaml:"auth_token" json:"auth_token"`
	AllowConfigWrite bool   `yaml:"allow_config_write" json:"allow_config_write"`
	ProxyUpstream    string `yaml:"proxy_upstream,omitempty" json:"proxy_upstream,omitempty"`
	OAuthEnabled     bool   `yaml:"oauth_enabled" json:"oauth_enabled"`
	OAuthIssuer      string `yaml:"oauth_issuer,omitempty" json:"oauth_issuer,omitempty"`
	OAuthPassword    string `yaml:"oauth_password,omitempty" json:"oauth_password,omitempty"`
}

// Config is the complete configuration for obsidian-headless-syncer.
type Config struct {
	VaultDir   string       `yaml:"vault_dir" json:"vault_dir"`
	DBPath     string       `yaml:"db_path" json:"db_path"`
	ConfigPath string       `yaml:"-" json:"-"`
	SetupURI   string       `yaml:"-" json:"-"`
	S3         S3Config     `yaml:"s3" json:"s3"`
	Crypto     CryptoConfig `yaml:"crypto" json:"crypto"`
	Sync       SyncConfig   `yaml:"sync" json:"sync"`
	MCP        MCPConfig    `yaml:"mcp" json:"mcp"`
}

// DefaultConfig returns a Config populated with safe, Cloudflare-R2-friendly defaults.
func DefaultConfig() *Config {
	return &Config{
		VaultDir: "./vault",
		DBPath:   "./data/metadata.db",
		S3: S3Config{
			Region: "auto",
		},
		Crypto: CryptoConfig{
			Encrypt:                     true,
			E2EEAlgorithm:               "v2",
			UseDynamicIterationCount:    true,
			PathNormalizationVersion:    1,
			HandleFilenameCaseSensitive: true,
			CustomChunkSize:             50 * 1024,
			MinimumChunkSize:            20,
			HashAlg:                     "xxhash64",
		},
		Sync: SyncConfig{
			Sequence:           SequencePullThenPush,
			PullInterval:       30 * time.Second,
			PushInterval:       15 * time.Second,
			WatchFS:            true,
			PushOnFSEvent:      true,
			PushOnMCPWrite:     true,
			PullBeforeMCPRead:  false,
			Debounce:           2 * time.Second,
			ConflictPolicy:     ConflictAutoMerge,
			SyncHiddenFiles:    false,
			SyncCustomisations: false,
		},
		MCP: MCPConfig{
			Enabled:          true,
			Addr:             ":8765",
			AllowConfigWrite: true,
			OAuthEnabled:     true,
		},
	}
}

// LoadFromFile loads YAML configuration from path into a copy of DefaultConfig.
// If the file does not exist, it returns DefaultConfig without error.
func LoadFromFile(path string) (*Config, error) {
	cfg := DefaultConfig()
	cfg.ConfigPath = path
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.ConfigPath = path
	return cfg, nil
}

// Save writes the configuration to path atomically (0600 permissions because it may contain secrets).
func (c *Config) Save(path string) error {
	if path == "" {
		path = c.ConfigPath
	}
	if path == "" {
		return errors.New("config path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir config dir: %w", err)
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write config tmp: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename config: %w", err)
	}
	c.ConfigPath = path
	return nil
}

// ApplyEnv overrides configuration fields from LIVESYNC_* environment variables.
func (c *Config) ApplyEnv() error {
	if v := os.Getenv("LIVESYNC_VAULT_DIR"); v != "" {
		c.VaultDir = v
	}
	if v := os.Getenv("LIVESYNC_DB_PATH"); v != "" {
		c.DBPath = v
	}
	if v := os.Getenv("LIVESYNC_SETUP_URI"); v != "" {
		c.SetupURI = v
	}
	if v := os.Getenv("LIVESYNC_S3_ENDPOINT"); v != "" {
		c.S3.Endpoint = v
	}
	if v := os.Getenv("LIVESYNC_S3_REGION"); v != "" {
		c.S3.Region = v
	}
	if v := os.Getenv("LIVESYNC_S3_BUCKET"); v != "" {
		c.S3.Bucket = v
	}
	if v, ok := os.LookupEnv("LIVESYNC_S3_PREFIX"); ok {
		c.S3.Prefix = v
	}
	if v := os.Getenv("LIVESYNC_S3_ACCESS_KEY"); v != "" {
		c.S3.AccessKey = v
	}
	if v := os.Getenv("LIVESYNC_S3_SECRET_KEY"); v != "" {
		c.S3.SecretKey = v
	}
	if v := os.Getenv("LIVESYNC_S3_PATH_STYLE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_S3_PATH_STYLE: %w", err)
		}
		c.S3.ForcePathStyle = b
	}
	if v := os.Getenv("LIVESYNC_PASSPHRASE"); v != "" {
		c.Crypto.Passphrase = v
		c.Crypto.Encrypt = true
	}
	if v := os.Getenv("LIVESYNC_ENCRYPT"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_ENCRYPT: %w", err)
		}
		c.Crypto.Encrypt = b
	}
	if v := os.Getenv("LIVESYNC_SYNC_SEQUENCE"); v != "" {
		c.Sync.Sequence = SyncSequence(v)
	}
	if v := os.Getenv("LIVESYNC_PULL_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_PULL_INTERVAL: %w", err)
		}
		c.Sync.PullInterval = d
	}
	if v := os.Getenv("LIVESYNC_PUSH_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_PUSH_INTERVAL: %w", err)
		}
		c.Sync.PushInterval = d
	}
	if v := os.Getenv("LIVESYNC_WATCH_FS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_WATCH_FS: %w", err)
		}
		c.Sync.WatchFS = b
	}
	if v := os.Getenv("LIVESYNC_PUSH_ON_FS_EVENT"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_PUSH_ON_FS_EVENT: %w", err)
		}
		c.Sync.PushOnFSEvent = b
	}
	if v := os.Getenv("LIVESYNC_PUSH_ON_MCP_WRITE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_PUSH_ON_MCP_WRITE: %w", err)
		}
		c.Sync.PushOnMCPWrite = b
	}
	if v := os.Getenv("LIVESYNC_PULL_BEFORE_MCP_READ"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_PULL_BEFORE_MCP_READ: %w", err)
		}
		c.Sync.PullBeforeMCPRead = b
	}
	if v := os.Getenv("LIVESYNC_DEBOUNCE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_DEBOUNCE: %w", err)
		}
		c.Sync.Debounce = d
	}
	if v := os.Getenv("LIVESYNC_CONFLICT_POLICY"); v != "" {
		c.Sync.ConflictPolicy = ConflictPolicy(v)
	}
	if v := os.Getenv("LIVESYNC_MCP_ENABLED"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_MCP_ENABLED: %w", err)
		}
		c.MCP.Enabled = b
	}
	if v := os.Getenv("LIVESYNC_MCP_ADDR"); v != "" {
		c.MCP.Addr = v
	}
	if v := os.Getenv("LIVESYNC_MCP_AUTH_TOKEN"); v != "" {
		c.MCP.AuthToken = v
	}
	if v := os.Getenv("LIVESYNC_MCP_PROXY_UPSTREAM"); v != "" {
		c.MCP.ProxyUpstream = v
	}
	if v := os.Getenv("LIVESYNC_MCP_OAUTH"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_MCP_OAUTH: %w", err)
		}
		c.MCP.OAuthEnabled = b
	}
	if v := os.Getenv("LIVESYNC_MCP_OAUTH_ISSUER"); v != "" {
		c.MCP.OAuthIssuer = v
	}
	if v := os.Getenv("LIVESYNC_MCP_OAUTH_PASSWORD"); v != "" {
		c.MCP.OAuthPassword = v
	}
	if v := os.Getenv("LIVESYNC_MCP_ALLOW_CONFIG_WRITE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid LIVESYNC_MCP_ALLOW_CONFIG_WRITE: %w", err)
		}
		c.MCP.AllowConfigWrite = b
	}
	return nil
}

// Validate checks that required fields and enums are valid.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.VaultDir) == "" {
		return errors.New("vault_dir is required")
	}
	if strings.TrimSpace(c.DBPath) == "" {
		return errors.New("db_path is required")
	}
	if strings.TrimSpace(c.S3.Bucket) == "" {
		return errors.New("s3.bucket is required")
	}
	if strings.TrimSpace(c.S3.Endpoint) == "" {
		return errors.New("s3.endpoint is required (e.g. https://<account-id>.r2.cloudflarestorage.com)")
	}
	if strings.TrimSpace(c.S3.AccessKey) == "" || strings.TrimSpace(c.S3.SecretKey) == "" {
		return errors.New("s3.access_key and s3.secret_key are required")
	}
	if c.Crypto.Encrypt && c.Crypto.Passphrase == "" {
		return errors.New("crypto.passphrase is required when crypto.encrypt is true")
	}
	switch c.Sync.Sequence {
	case SequencePullThenPush, SequencePushThenPull, SequencePullOnly, SequencePushOnly:
	default:
		return fmt.Errorf("invalid sync.sequence %q", c.Sync.Sequence)
	}
	switch c.Sync.ConflictPolicy {
	case ConflictAutoMerge, ConflictKeepBoth, ConflictRemoteWins, ConflictLocalWins:
	default:
		return fmt.Errorf("invalid sync.conflict_policy %q", c.Sync.ConflictPolicy)
	}
	return nil
}

// Redact returns a deep copy of Config with sensitive credentials masked.
func (c *Config) Redact() *Config {
	cp := *c
	cp.S3.AccessKey = maskSecret(cp.S3.AccessKey)
	cp.S3.SecretKey = maskSecret(cp.S3.SecretKey)
	cp.Crypto.Passphrase = maskSecret(cp.Crypto.Passphrase)
	cp.Crypto.IDDerivationKey = maskSecret(cp.Crypto.IDDerivationKey)
	cp.MCP.AuthToken = maskSecret(cp.MCP.AuthToken)
	cp.MCP.OAuthPassword = maskSecret(cp.MCP.OAuthPassword)
	if len(c.S3.CustomHeaders) > 0 {
		cp.S3.CustomHeaders = make(map[string]string, len(c.S3.CustomHeaders))
		for k := range c.S3.CustomHeaders {
			cp.S3.CustomHeaders[k] = "***"
		}
	}
	return &cp
}

func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 4 {
		return "****"
	}
	return s[:2] + strings.Repeat("*", len(s)-4) + s[len(s)-2:]
}
