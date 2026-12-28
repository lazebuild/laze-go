package codec_test

import (
	"testing"
	"unicode/utf8"

	"laze.build/laze/internal/codec"
)

// TestValidUTF8 checks every text of up to three bytes, and every start of four with each class of last
// byte, after enough ASCII to cross a word.
func TestValidUTF8(t *testing.T) {
	b := []byte("ascii...")
	check := func(b []byte) {
		if got, want := codec.ValidUTF8(b), utf8.Valid(b); got != want {
			t.Fatalf("% x: %v", b, got)
		}
	}
	check(nil)
	check(b)
	for c := range 1 << 24 {
		if c < 1<<8 {
			check(append(b, byte(c)))
		}
		if c < 1<<16 {
			check(append(b, byte(c>>8), byte(c)))
		}
		check([]byte{byte(c >> 16), byte(c >> 8), byte(c)})
		if c>>16 >= 0xf0 {
			for _, last := range []byte{0x7f, 0x80, 0xbf, 0xc0} {
				check([]byte{byte(c >> 16), byte(c >> 8), byte(c), last})
			}
		}
	}
}
