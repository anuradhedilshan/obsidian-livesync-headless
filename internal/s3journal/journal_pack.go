package s3journal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/crypto"
)

// Revisions represents CouchDB's _revisions history tree.
type Revisions struct {
	Start int      `json:"start"`
	IDs   []string `json:"ids"`
}

// Doc represents a CouchDB/LiveSync document inside a journal pack.
type Doc struct {
	ID        string         `json:"_id"`
	Rev       string         `json:"_rev,omitempty"`
	Revisions *Revisions     `json:"_revisions,omitempty"`
	Deleted   bool           `json:"_deleted,omitempty"`
	Type      string         `json:"type,omitempty"`
	Path      string         `json:"path,omitempty"`
	CTime     int64          `json:"ctime,omitempty"`
	MTime     int64          `json:"mtime,omitempty"`
	Size      int64          `json:"size,omitempty"`
	Children  []string       `json:"children,omitempty"`
	Data      string         `json:"data,omitempty"`
	LogicalDel bool          `json:"deleted,omitempty"`
	Encrypted bool           `json:"e_,omitempty"`
	Eden      map[string]any `json:"eden,omitempty"`
	Extra     map[string]any `json:"-"`
}

const unitSplit = '\x1f'

// escapeNewLine matches LiveSync's escapeNewLineFromString.
func escapeNewLine(s string) string {
	if !strings.ContainsAny(s, "\n\r") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	b.WriteString(`\f`)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func unescapeNewLine(s string) string {
	if !strings.HasPrefix(s, `\f`) {
		return s
	}
	s = s[2:]
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			case 'r':
				b.WriteByte('\r')
				i++
				continue
			case '\\':
				b.WriteByte('\\')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// SerializeDoc serializes a Doc into LiveSync's journal record frame.
func SerializeDoc(doc Doc) ([]byte, error) {
	if strings.HasPrefix(doc.ID, "h:") {
		line := fmt.Sprintf("~%s%c%s\n", doc.ID, unitSplit, escapeNewLine(doc.Data))
		return []byte(line), nil
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// DecodeJournalRecords parses newline-delimited JSON and compact "~h:" chunk frames.
func DecodeJournalRecords(data []byte) ([]Doc, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != '\n' {
		return nil, errors.New("journal pack does not end with newline")
	}
	lines := bytes.Split(data[:len(data)-1], []byte{'\n'})
	docs := make([]Doc, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			return nil, errors.New("empty frame in journal pack")
		}
		s := string(line)
		if strings.HasPrefix(s, "~") {
			sep := strings.IndexByte(s, unitSplit)
			if sep == -1 {
				return nil, errors.New("invalid compact chunk frame")
			}
			idPart := s[1:sep]
			if !strings.HasPrefix(idPart, "h:") || len(idPart) <= 2 {
				return nil, fmt.Errorf("invalid compact chunk id %q", idPart)
			}
			docs = append(docs, Doc{
				ID:   idPart,
				Type: "leaf",
				Data: unescapeNewLine(s[sep+1:]),
			})
			continue
		}
		var d Doc
		if err := json.Unmarshal(line, &d); err != nil {
			return nil, fmt.Errorf("parse journal json frame: %w", err)
		}
		if d.ID == "" {
			return nil, errors.New("journal doc missing _id")
		}
		docs = append(docs, d)
	}
	return docs, nil
}

// DecodeJournalPack decrypts, inflates, and parses a downloaded S3 journal pack.
func DecodeJournalPack(raw []byte, cfg config.CryptoConfig, pbkdf2Salt []byte) ([]Doc, error) {
	payload := raw
	if cfg.Encrypt && cfg.Passphrase != "" {
		var err error
		if strings.EqualFold(cfg.E2EEAlgorithm, "v1") || strings.EqualFold(cfg.E2EEAlgorithm, "forcev1") {
			payload, err = crypto.DecryptBinaryV1(raw, cfg.Passphrase, cfg.UseDynamicIterationCount)
		} else {
			payload, err = crypto.DecryptBinaryHKDF(raw, cfg.Passphrase, pbkdf2Salt)
			if err != nil {
				// Fallback to V1 if V2 fails (matching JournalSyncCore.decryptDownloaded)
				if v1, v1err := crypto.DecryptBinaryV1(raw, cfg.Passphrase, cfg.UseDynamicIterationCount); v1err == nil {
					payload = v1
					err = nil
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("decrypt journal pack: %w", err)
		}
	}

	inflated, err := crypto.DecompressDeflateRaw(payload)
	if err != nil {
		return nil, fmt.Errorf("inflate journal pack: %w", err)
	}
	return DecodeJournalRecords(inflated)
}

// EncodeJournalPack serializes, compresses, and encrypts docs into an S3 journal pack.
func EncodeJournalPack(docs []Doc, cfg config.CryptoConfig, pbkdf2Salt []byte) ([]byte, error) {
	var buf bytes.Buffer
	for _, d := range docs {
		frame, err := SerializeDoc(d)
		if err != nil {
			return nil, err
		}
		buf.Write(frame)
	}
	compressed, err := crypto.CompressDeflateRaw(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("deflate journal pack: %w", err)
	}
	if !cfg.Encrypt || cfg.Passphrase == "" {
		return compressed, nil
	}
	if strings.EqualFold(cfg.E2EEAlgorithm, "v1") || strings.EqualFold(cfg.E2EEAlgorithm, "forcev1") {
		return crypto.EncryptBinaryV1(compressed, cfg.Passphrase, cfg.UseDynamicIterationCount)
	}
	return crypto.EncryptBinaryHKDF(compressed, cfg.Passphrase, pbkdf2Salt)
}
