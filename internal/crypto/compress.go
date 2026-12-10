package crypto

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
)

// MarkShiftCompressed is the exact prefix used by LiveSync's compress.ts (\x0eLZ\x1d).
const MarkShiftCompressed = "\x0eLZ\x1d"

// CompressDeflateRaw compresses bytes using raw DEFLATE at level 8 (matching fflate.deflate level 8).
func CompressDeflateRaw(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, 8)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecompressDeflateRaw decompresses raw DEFLATE (and falls back to zlib if needed, matching fflate.inflate).
func DecompressDeflateRaw(data []byte) ([]byte, error) {
	r := flate.NewReader(bytes.NewReader(data))
	out, err := io.ReadAll(r)
	_ = r.Close()
	if err == nil {
		return out, nil
	}
	zr, zerr := zlib.NewReader(bytes.NewReader(data))
	if zerr != nil {
		return nil, fmt.Errorf("inflate raw: %w", err)
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

// CompressText applies LiveSync's _compressText logic (raw DEFLATE level 8 + Base64).
func CompressText(text string, isBase64Binary bool) (string, error) {
	var raw []byte
	if isBase64Binary {
		var err error
		raw, err = base64.StdEncoding.DecodeString(text)
		if err != nil {
			isBase64Binary = false
			raw = []byte(text)
		}
	} else {
		raw = []byte(text)
	}
	if len(raw) == 0 {
		return "", nil
	}
	df, err := CompressDeflateRaw(raw)
	if err != nil {
		return "", err
	}
	prefix := ""
	if isBase64Binary {
		prefix = "~"
	}
	return prefix + base64.StdEncoding.EncodeToString(df), nil
}

// DecompressText reverses LiveSync's _compressText logic.
func DecompressText(compressed string) (string, error) {
	if compressed == "" {
		return "", nil
	}
	isBinary := strings.HasPrefix(compressed, "~")
	src := compressed
	if isBinary {
		src = compressed[1:]
	}
	if src == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(src)
	if err != nil {
		return "", fmt.Errorf("decompress base64: %w", err)
	}
	if len(raw) == 0 {
		return "", nil
	}
	out, err := DecompressDeflateRaw(raw)
	if err != nil {
		return "", err
	}
	if isBinary {
		return base64.StdEncoding.EncodeToString(out), nil
	}
	return string(out), nil
}

// DecompressDocData decompresses doc.data if it starts with MarkShiftCompressed.
func DecompressDocData(data string) (string, error) {
	if strings.HasPrefix(data, MarkShiftCompressed) {
		return DecompressText(strings.TrimPrefix(data, MarkShiftCompressed))
	}
	return data, nil
}

// CompressDocData compresses doc.data with MarkShiftCompressed only if the result is shorter.
func CompressDocData(data string, isBinary bool) (string, error) {
	if strings.HasPrefix(data, MarkShiftCompressed) {
		return data, nil
	}
	c, err := CompressText(data, isBinary)
	if err != nil {
		return "", err
	}
	candidate := MarkShiftCompressed + c
	if len(candidate) < len(data) {
		return candidate, nil
	}
	return data, nil
}
