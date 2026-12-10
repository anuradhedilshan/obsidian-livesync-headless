package config

import (
	"encoding/base64"
	"net/url"
	"testing"

	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
)

func TestDecodeSetupURIWithoutPassphrase(t *testing.T) {
	rawJSON := `{"endpoint":"https://example.r2.cloudflarestorage.com","region":"auto","bucket":"my-vault","accessKey":"ak","secretKey":"sk","encrypt":true,"passphrase":"vault-e2ee-pass","E2EEAlgorithm":"v2"}`

	t.Run("plain JSON URL-encoded", func(t *testing.T) {
		uri := setupURIBase + url.QueryEscape(rawJSON)
		cfg := DefaultConfig()
		if err := DecodeSetupURI(uri, "", cfg); err != nil {
			t.Fatalf("DecodeSetupURI plain JSON failed: %v", err)
		}
		if cfg.S3.Bucket != "my-vault" || cfg.Crypto.Passphrase != "vault-e2ee-pass" {
			t.Fatalf("unexpected decoded config: bucket=%q pass=%q", cfg.S3.Bucket, cfg.Crypto.Passphrase)
		}
	})

	t.Run("base64 JSON without passphrase", func(t *testing.T) {
		b64 := base64.StdEncoding.EncodeToString([]byte(rawJSON))
		uri := setupURIBase + url.QueryEscape(b64)
		cfg := DefaultConfig()
		if err := DecodeSetupURI(uri, "", cfg); err != nil {
			t.Fatalf("DecodeSetupURI base64 JSON failed: %v", err)
		}
		if cfg.S3.Bucket != "my-vault" || cfg.S3.AccessKey != "ak" {
			t.Fatalf("unexpected decoded config: %+v", cfg.S3)
		}
	})

	t.Run("V1 encrypted with empty passphrase", func(t *testing.T) {
		enc, err := crypto.EncryptStringV1(rawJSON, "", true)
		if err != nil {
			t.Fatalf("EncryptStringV1 failed: %v", err)
		}
		uri := setupURIBase + url.QueryEscape(enc)
		cfg := DefaultConfig()
		if err := DecodeSetupURI(uri, "", cfg); err != nil {
			t.Fatalf("DecodeSetupURI empty passphrase V1 failed: %v", err)
		}
		if cfg.S3.Bucket != "my-vault" {
			t.Fatalf("unexpected decoded bucket: %q", cfg.S3.Bucket)
		}
	})

	t.Run("official time-bound Setup URI derivation vector", func(t *testing.T) {
		got := ephemeralSetupURIPassphraseForWindow("test-passphrase", 1234)
		want := "b39361c51f0b7bd835554db1dffbc9a540fb30789aa62bf53e39e07d1073013b"
		if got != want {
			t.Fatalf("ephemeralSetupURIPassphraseForWindow mismatch: got %q want %q", got, want)
		}
	})
}
