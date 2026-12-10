package s3journal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
)

const (
	SyncParametersKey = "_obsidian_livesync_journal_sync_parameters.json"
	MilestoneKey      = "_00000000-milestone.json"
)

// SyncParameters represents _obsidian_livesync_journal_sync_parameters.json (never encrypted).
type SyncParameters struct {
	ProtocolVersion int    `json:"protocolVersion"`
	PBKDF2Salt      string `json:"pbkdf2salt"`
}

// Milestone represents _00000000-milestone.json in S3/R2.
type Milestone struct {
	Locked        bool           `json:"locked"`
	AcceptedNodes []string       `json:"accepted_nodes"`
	TweakValues   map[string]any `json:"tweak_values,omitempty"`
}

// FetchSyncParameters downloads and decodes _obsidian_livesync_journal_sync_parameters.json.
// Returns the raw 32-byte PBKDF2 salt alongside the struct.
func FetchSyncParameters(ctx context.Context, client *Client) (*SyncParameters, []byte, error) {
	raw, err := client.Download(ctx, SyncParametersKey)
	if err != nil {
		return nil, nil, err
	}
	var sp SyncParameters
	if err := json.Unmarshal(raw, &sp); err != nil {
		return nil, nil, fmt.Errorf("parse sync parameters: %w", err)
	}
	var salt []byte
	if sp.PBKDF2Salt != "" {
		salt, err = base64.StdEncoding.DecodeString(sp.PBKDF2Salt)
		if err != nil {
			return nil, nil, fmt.Errorf("decode pbkdf2salt: %w", err)
		}
	}
	return &sp, salt, nil
}

// FetchMilestone downloads and optionally decrypts _00000000-milestone.json.
func FetchMilestone(ctx context.Context, client *Client, cfg config.CryptoConfig, salt []byte) (*Milestone, error) {
	raw, err := client.Download(ctx, MilestoneKey)
	if err != nil {
		return nil, err
	}
	payload := raw
	if cfg.Encrypt && cfg.Passphrase != "" && len(raw) > 0 && raw[0] != '{' {
		if strings.EqualFold(cfg.E2EEAlgorithm, "v1") || strings.EqualFold(cfg.E2EEAlgorithm, "forcev1") {
			payload, err = crypto.DecryptBinaryV1(raw, cfg.Passphrase, cfg.UseDynamicIterationCount)
		} else if len(salt) > 0 {
			payload, err = crypto.DecryptBinaryHKDF(raw, cfg.Passphrase, salt)
		} else {
			return nil, errors.New("milestone is encrypted but pbkdf2salt is missing")
		}
		if err != nil {
			return nil, fmt.Errorf("decrypt milestone: %w", err)
		}
	}
	var ms Milestone
	if err := json.Unmarshal(payload, &ms); err != nil {
		return nil, fmt.Errorf("parse milestone: %w", err)
	}
	return &ms, nil
}
