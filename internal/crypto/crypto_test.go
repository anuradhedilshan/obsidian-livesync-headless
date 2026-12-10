package crypto

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type goldenVectors struct {
	Passphrase          string   `json:"passphrase"`
	PBKDF2SaltBase64    string   `json:"pbkdf2SaltBase64"`
	PlainText           string   `json:"plainText"`
	HKDFStr             string   `json:"hkdfStr"`
	HKDFBinBase64       string   `json:"hkdfBinBase64"`
	HKDFEph             string   `json:"hkdfEph"`
	V1Str               string   `json:"v1Str"`
	V1BinBase64         string   `json:"v1BinBase64"`
	Compressed          string   `json:"compressed"`
	MarkShiftCompressed string   `json:"markShiftCompressed"`
	RabinKarpChunks     []string `json:"rabinKarpChunks"`
}

func loadGolden(t *testing.T) goldenVectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "testvectors", "golden_vectors.json"))
	if err != nil {
		t.Fatalf("read golden_vectors.json: %v", err)
	}
	var gv goldenVectors
	if err := json.Unmarshal(raw, &gv); err != nil {
		t.Fatalf("unmarshal golden_vectors.json: %v", err)
	}
	return gv
}

func TestGoldenHKDFAndV1AndCompress(t *testing.T) {
	gv := loadGolden(t)
	salt, err := base64.StdEncoding.DecodeString(gv.PBKDF2SaltBase64)
	if err != nil {
		t.Fatalf("decode salt: %v", err)
	}

	// 1. HKDF string decrypt
	gotStr, err := DecryptStringHKDF(gv.HKDFStr, gv.Passphrase, salt)
	if err != nil {
		t.Fatalf("DecryptStringHKDF failed: %v", err)
	}
	if gotStr != gv.PlainText {
		t.Fatalf("DecryptStringHKDF mismatch: got %q want %q", gotStr, gv.PlainText)
	}

	// 2. HKDF binary decrypt
	hkdfBin, err := base64.StdEncoding.DecodeString(gv.HKDFBinBase64)
	if err != nil {
		t.Fatalf("decode hkdfBin: %v", err)
	}
	gotBin, err := DecryptBinaryHKDF(hkdfBin, gv.Passphrase, salt)
	if err != nil {
		t.Fatalf("DecryptBinaryHKDF failed: %v", err)
	}
	if string(gotBin) != gv.PlainText {
		t.Fatalf("DecryptBinaryHKDF mismatch")
	}

	// 3. HKDF roundtrip
	enc, err := EncryptStringHKDF(gv.PlainText, gv.Passphrase, salt)
	if err != nil {
		t.Fatalf("EncryptStringHKDF failed: %v", err)
	}
	dec, err := DecryptStringHKDF(enc, gv.Passphrase, salt)
	if err != nil || dec != gv.PlainText {
		t.Fatalf("HKDF roundtrip failed: err=%v", err)
	}

	// 4. HKDF ephemeral salt decrypt
	gotEph, err := DecryptEphemeralHKDF(gv.HKDFEph, gv.Passphrase)
	if err != nil {
		t.Fatalf("DecryptEphemeralHKDF failed: %v", err)
	}
	if gotEph != gv.PlainText {
		t.Fatalf("DecryptEphemeralHKDF mismatch")
	}

	// 5. V1 string decrypt
	gotV1Str, err := DecryptStringV1(gv.V1Str, gv.Passphrase, true)
	if err != nil {
		t.Fatalf("DecryptStringV1 failed: %v", err)
	}
	if gotV1Str != gv.PlainText {
		t.Fatalf("DecryptStringV1 mismatch")
	}

	// 6. V1 binary decrypt
	v1Bin, err := base64.StdEncoding.DecodeString(gv.V1BinBase64)
	if err != nil {
		t.Fatalf("decode v1Bin: %v", err)
	}
	gotV1Bin, err := DecryptBinaryV1(v1Bin, gv.Passphrase, true)
	if err != nil {
		t.Fatalf("DecryptBinaryV1 failed: %v", err)
	}
	if string(gotV1Bin) != gv.PlainText {
		t.Fatalf("DecryptBinaryV1 mismatch")
	}

	// 7. Compression marker & decompress
	if gv.MarkShiftCompressed != MarkShiftCompressed {
		t.Fatalf("MarkShiftCompressed mismatch: %q vs %q", gv.MarkShiftCompressed, MarkShiftCompressed)
	}
	gotDecomp, err := DecompressDocData(gv.Compressed)
	if err != nil {
		t.Fatalf("DecompressDocData failed: %v", err)
	}
	if gotDecomp != gv.PlainText {
		t.Fatalf("DecompressDocData mismatch")
	}

	// 8. Compress roundtrip
	compRT, err := CompressDocData(gv.PlainText, false)
	if err != nil {
		t.Fatalf("CompressDocData failed: %v", err)
	}
	decompRT, err := DecompressDocData(compRT)
	if err != nil || decompRT != gv.PlainText {
		t.Fatalf("CompressDocData roundtrip failed: err=%v", err)
	}
}
