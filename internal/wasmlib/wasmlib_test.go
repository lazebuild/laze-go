package wasmlib_test

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

//go:embed liblazec.wasm.sha256
var pinned string

func TestPinned(t *testing.T) {
	b, err := os.ReadFile("liblazec.wasm")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != strings.TrimSpace(pinned) {
		t.Fatalf("liblazec.wasm is %s, pinned %s", got, pinned)
	}
}
