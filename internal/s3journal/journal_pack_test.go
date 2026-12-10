package s3journal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
)

func TestJournalPackRoundtripAndGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "testvectors", "golden_vectors.json"))
	if err != nil {
		t.Fatalf("read golden_vectors.json: %v", err)
	}
	var gv struct {
		JournalMetaLine  string `json:"journalMetaLine"`
		JournalChunkLine string `json:"journalChunkLine"`
	}
	if err := json.Unmarshal(raw, &gv); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// Verify decoding golden lines from commonlib
	combined := append([]byte(gv.JournalMetaLine), []byte(gv.JournalChunkLine)...)
	docs, err := DecodeJournalRecords(combined)
	if err != nil {
		t.Fatalf("DecodeJournalRecords failed: %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("expected 2 docs, got %d", len(docs))
	}
	if docs[0].ID != "test.md" || docs[1].ID != "h:123" || docs[1].Data != "line1\nline2" {
		t.Fatalf("unexpected decoded docs: %+v", docs)
	}

	// Full encrypted journal pack roundtrip (HKDF V2)
	salt := make([]byte, 32)
	for i := range salt {
		salt[i] = byte(i + 1)
	}
	cryptoCfg := config.CryptoConfig{
		Encrypt:       true,
		Passphrase:    "test-passphrase-123",
		E2EEAlgorithm: "v2",
	}
	packed, err := EncodeJournalPack(docs, cryptoCfg, salt)
	if err != nil {
		t.Fatalf("EncodeJournalPack failed: %v", err)
	}
	unpacked, err := DecodeJournalPack(packed, cryptoCfg, salt)
	if err != nil {
		t.Fatalf("DecodeJournalPack failed: %v", err)
	}
	if len(unpacked) != 2 || unpacked[0].ID != "test.md" || unpacked[1].Data != "line1\nline2" {
		t.Fatalf("roundtrip mismatch: %+v", unpacked)
	}
}
