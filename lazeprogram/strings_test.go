package lazeprogram

import (
	"bytes"
	"testing"
)

// TestSearch compares the Two-Way search with the standard library's on every needle and
// haystack of up to 4 and 9 bytes over a two-letter alphabet, which holds every kind of period.
func TestSearch(t *testing.T) {
	words := func(max int) [][]byte {
		out := [][]byte{{}}
		for n := 1; n <= max; n++ {
			for bits := range 1 << n {
				w := make([]byte, n)
				for i := range w {
					w[i] = 'a' + byte(bits>>i&1)
				}
				out = append(out, w)
			}
		}
		return out
	}
	for _, n := range words(4) {
		if len(n) == 0 {
			continue
		}
		for _, h := range words(9) {
			if got, want := index(h, n), bytes.Index(h, n); got != want {
				t.Fatalf("index(%q, %q) = %d, want %d", h, n, got, want)
			}
			if got, want := lastIndex(h, n), bytes.LastIndex(h, n); got != want {
				t.Fatalf("lastIndex(%q, %q) = %d, want %d", h, n, got, want)
			}
			s, k := newSearch(h, n), 0
			for s.apart() >= 0 {
				k++
			}
			if want := bytes.Count(h, n); k != want {
				t.Fatalf("%q in %q apart: %d, want %d", n, h, k, want)
			}
		}
	}
}
