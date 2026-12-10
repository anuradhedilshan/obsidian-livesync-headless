package chunker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSplitPiecesRabinKarpGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "testvectors", "golden_vectors.json"))
	if err != nil {
		t.Fatalf("read golden_vectors.json: %v", err)
	}
	var gv struct {
		PlainText       string   `json:"plainText"`
		RabinKarpChunks []string `json:"rabinKarpChunks"`
	}
	if err := json.Unmarshal(raw, &gv); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	got := SplitPiecesRabinKarp([]byte(gv.PlainText), true, 50*1024, 20)
	if !reflect.DeepEqual(got, gv.RabinKarpChunks) {
		t.Fatalf("chunks mismatch: got %v want %v", got, gv.RabinKarpChunks)
	}

	reassembled, err := Reassemble(got, true)
	if err != nil {
		t.Fatalf("Reassemble failed: %v", err)
	}
	if string(reassembled) != gv.PlainText {
		t.Fatalf("Reassemble mismatch")
	}
}
