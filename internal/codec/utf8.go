package codec

import (
	"encoding/binary"
	"unicode/utf8"
)

// ValidUTF8 reports whether b is UTF-8. A short text skips the ASCII words at its start, then takes one load
// and one shift for each byte, with no branch, by an automaton of 9 states (RFC 3629). A long one takes
// utf8.Valid, which skips ASCII words anywhere in it.
func ValidUTF8(b []byte) bool {
	if len(b) > 64 {
		return utf8.Valid(b)
	}
	const high = 0x8080808080808080
	for len(b) >= 8 && binary.LittleEndian.Uint64(b)&high == 0 {
		b = b[8:]
	}
	state := uint64(utf8Start)
	for _, c := range b {
		state = utf8Next[c] >> (state & 63)
	}
	return state&63 == utf8Start
}

// The states of the automaton: between two scalar values, past a byte that no UTF-8 has there, and what
// may come next inside one. Each is the shift of 6 bits of a word, which are the next state.
const (
	utf8Bad   = 6 * iota // bits that are 0 lead here from any byte
	utf8Start            // a first byte
	utf8One              // one byte 80 to BF
	utf8Two              // two of them
	utf8Three            // three of them
	utf8E0               // A0 to BF, then one
	utf8ED               // 80 to 9F, then one, which leaves out the surrogates
	utf8F0               // 90 to BF, then two
	utf8F4               // 80 to 8F, then two
)

// utf8Next has the next state for each byte, at each state's shift.
var utf8Next = func() (next [256]uint64) {
	set := func(from uint64, lo, hi int, to uint64) {
		for c := lo; c <= hi; c++ {
			next[c] |= to << from
		}
	}
	set(utf8Start, 0x00, 0x7f, utf8Start)
	set(utf8Start, 0xc2, 0xdf, utf8One)
	set(utf8Start, 0xe0, 0xe0, utf8E0)
	set(utf8Start, 0xe1, 0xec, utf8Two)
	set(utf8Start, 0xed, 0xed, utf8ED)
	set(utf8Start, 0xee, 0xef, utf8Two)
	set(utf8Start, 0xf0, 0xf0, utf8F0)
	set(utf8Start, 0xf1, 0xf3, utf8Three)
	set(utf8Start, 0xf4, 0xf4, utf8F4)
	set(utf8One, 0x80, 0xbf, utf8Start)
	set(utf8Two, 0x80, 0xbf, utf8One)
	set(utf8Three, 0x80, 0xbf, utf8Two)
	set(utf8E0, 0xa0, 0xbf, utf8One)
	set(utf8ED, 0x80, 0x9f, utf8One)
	set(utf8F0, 0x90, 0xbf, utf8Two)
	set(utf8F4, 0x80, 0x8f, utf8Two)
	return next
}()
