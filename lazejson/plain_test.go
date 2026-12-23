package lazejson_test

import (
	"bytes"
	"testing"

	"laze.build/laze/lazejson"
)

// TestPlainRun checks where a run ends for each length around the word sizes, with each byte at each
// place, and with a second byte after it that would end it too. A run said to be ASCII is.
func TestPlainRun(t *testing.T) {
	plain := func(c byte) bool { return c >= 0x20 && c != '"' && c != '\\' }
	for n := range 26 {
		s := bytes.Repeat([]byte{'a'}, n)
		if got, ascii := lazejson.PlainRun(s); got != n || !ascii {
			t.Fatalf("%d plain bytes: %d, ASCII %t", n, got, ascii)
		}
		for i := range n {
			for c := range 256 {
				s[i] = byte(c)
				want := n
				if !plain(byte(c)) {
					want = i
				}
				if got, ascii := lazejson.PlainRun(s); got != want || ascii && c >= 0x80 {
					t.Fatalf("%q: %d, ASCII %t, want %d", s, got, ascii, want)
				}
			}
			s[i] = '"'
			for j := i + 1; j < n; j++ {
				s[j] = 0x1f
				if got, _ := lazejson.PlainRun(s); got != i {
					t.Fatalf("%q: %d, want %d", s, got, i)
				}
				s[j] = 'a'
			}
			s[i] = 'a'
		}
	}
}
