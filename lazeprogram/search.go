package lazeprogram

import (
	"bytes"
	"unicode/utf8"
)

// search finds the occurrences of a needle in a haystack in time linear in both in the worst
// case, with no memory beyond its own. It is Crochemore and Perrin's Two-Way algorithm. An empty
// needle occurs at each code point boundary of the haystack, its ends included.
type search struct {
	h, n     []byte
	suffix   int  // the critical position: where the needle's right half starts
	period   int  // the needle's period, or with periodic false the shift after a match
	periodic bool // whether the needle's left half repeats at its period
	j        int  // where the next alignment starts in h
	memory   int  // how much of the needle's start is known to match at j
}

func newSearch(h, n []byte) search {
	s := search{h: h, n: n}
	if len(n) == 0 {
		return s
	}
	ms, p := maxSuffix(n, false)
	msr, pr := maxSuffix(n, true)
	if msr < ms {
		s.suffix, s.period = ms+1, p
	} else {
		s.suffix, s.period = msr+1, pr
	}
	if s.suffix+s.period <= len(n) && bytes.Equal(n[:s.suffix], n[s.period:s.period+s.suffix]) {
		s.periodic = true
	} else {
		s.period = max(s.suffix, len(n)-s.suffix) + 1
	}
	return s
}

// maxSuffix returns the start, less one, of the greatest suffix of n in byte order, or with rev
// in the reverse order, and its period.
func maxSuffix(n []byte, rev bool) (int, int) {
	ms, j, k, p := -1, 0, 1, 1
	for j+k < len(n) {
		a, b := n[j+k], n[ms+k]
		if rev {
			a, b = b, a
		}
		switch {
		case a < b:
			j += k
			k, p = 1, j-ms
		case a == b && k != p:
			k++
		case a == b:
			j += p
			k = 1
		default:
			ms, j = j, j+1
			k, p = 1, 1
		}
	}
	return ms, p
}

// next returns where the next occurrence starts, at or after the one before it, or -1.
func (s *search) next() int {
	h, n, m := s.h, s.n, len(s.n)
	if m == 0 {
		at := s.j
		switch {
		case at > len(h):
			return -1
		case at == len(h):
			s.j++
		default:
			_, k := utf8.DecodeRune(h[at:])
			s.j += k
		}
		return at
	}
	for s.j+m <= len(h) {
		j, memory := s.j, s.memory
		i := max(s.suffix, memory)
		for i < m && n[i] == h[i+j] {
			i++
		}
		if i < m {
			s.j += i - s.suffix + 1
			s.memory = 0
			continue
		}
		i = s.suffix - 1
		for i >= memory && n[i] == h[i+j] {
			i--
		}
		s.j += s.period
		if s.periodic {
			s.memory = m - s.period
		}
		if i < memory {
			return j
		}
	}
	return -1
}

// apart returns where the next occurrence starts that does not overlap the one before it, or -1.
func (s *search) apart() int {
	at := s.next()
	if at >= 0 && len(s.n) > 0 {
		s.j, s.memory = at+len(s.n), 0
	}
	return at
}

// index returns where the first occurrence of n in h starts, or -1.
func index(h, n []byte) int {
	s := newSearch(h, n)
	return s.next()
}

// lastIndex returns where the last occurrence of n in h starts, or -1.
func lastIndex(h, n []byte) int {
	s := newSearch(h, n)
	last := -1
	for at := s.next(); at >= 0; at = s.next() {
		last = at
	}
	return last
}
