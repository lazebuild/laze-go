package lazejson

import (
	"encoding/binary"
	"math/bits"
	"strconv"
	"unicode/utf8"

	"laze.build/laze/internal/order"
	meta "laze.build/laze/internal/schema"
)

// plainRun returns the length of the run at the start of s of bytes a string holds as they are,
// which are not `"`, `\` or a control, and whether the run is known to be ASCII, which it is not if a
// byte soon after it isn't. It takes eight bytes at a time. The last eight overlap those before them
// when the length is not a multiple of eight, and a shorter s is taken from both ends.
func plainRun(s []byte) (run int, ascii bool) {
	n, i, seen := len(s), 0, uint64(0)
	for ; n-i >= 8; i += 8 {
		w := binary.LittleEndian.Uint64(s[i:])
		seen |= w
		if stop := stops(w); stop != 0 {
			return i + bits.TrailingZeros64(stop)/8, seen&highs == 0
		}
	}
	if i == n {
		return n, seen&highs == 0
	}
	var w uint64
	switch {
	case n > 8:
		i, w = n-8, binary.LittleEndian.Uint64(s[n-8:])
	case n >= 4:
		w = uint64(le32(s)) | uint64(le32(s[n-4:]))<<32
	default:
		// The bytes of a run of one to three, in order, and spaces.
		w = uint64(s[0]) | uint64(s[n>>1])<<8 | uint64(s[n-1])<<16 | 0x2020202020<<24
	}
	stop := stops(w)
	if stop == 0 {
		return n, (seen|w)&highs == 0
	}
	at := bits.TrailingZeros64(stop) / 8
	if n < 8 && at >= 4 {
		at += n - 8
	}
	return i + at, (seen|w)&highs == 0
}

// ones has the low bit of each byte, and highs the high bit, which no ASCII byte has.
const (
	ones  = 0x0101010101010101
	highs = ones << 7
)

// stops returns a mask of the bytes of w that end a plain run: the high bit of the first such byte, and
// none below it.
func stops(w uint64) uint64 {
	q, b := w^(ones*'"'), w^(ones*'\\')
	return (((q - ones) &^ q) | ((b - ones) &^ b) | ((w - ones*0x20) &^ w)) & highs
}

// cutRune returns how many bytes at the end of s start a character that s doesn't have all of.
func cutRune(s []byte) int {
	for i := 1; i < utf8.UTFMax && i <= len(s); i++ {
		if tail := s[len(s)-i:]; utf8.RuneStart(tail[0]) {
			if utf8.FullRune(tail) {
				return 0
			}
			return i
		}
	}
	return 0
}

// These are what escape returns for an escape that stands for no character.
const (
	loneSurrogate rune = -1 - iota
	badEscape
)

// escape returns the character of the escape that s starts with, whose first byte is a `\`, and the length of
// the escape. A surrogate pair is one character. For a badEscape, the length is that of what is good. cut
// reports whether s ends inside the escape, or before what may be the second half of a pair.
func escape(s []byte) (r rune, size uint32, cut bool) {
	if len(s) == 1 {
		return badEscape, 1, true
	}
	switch c := s[1]; c {
	case '"', '\\', '/':
		return rune(c), 2, false
	case 'b':
		return '\b', 2, false
	case 'f':
		return '\f', 2, false
	case 'n':
		return '\n', 2, false
	case 'r':
		return '\r', 2, false
	case 't':
		return '\t', 2, false
	case 'u':
	default:
		return badEscape, 1, false
	}
	u, n := hex4(s[2:])
	switch {
	case n < 4:
		return badEscape, 2, 2+n == len(s)
	case u < 0xd800 || u > 0xdfff:
		return u, 6, false
	case u > 0xdbff || len(s) > 6 && s[6] != '\\' || len(s) > 7 && s[7] != 'u':
		return loneSurrogate, 6, false
	case len(s) < 8:
		return loneSurrogate, 6, true
	}
	l, n := hex4(s[8:])
	if n == 4 && l >= 0xdc00 && l <= 0xdfff {
		return 0x10000 + (u-0xd800)<<10 + (l - 0xdc00), 12, false
	}
	return loneSurrogate, 6, n < 4 && 8+n == len(s)
}

// hex4 returns the value of the hex digits that s starts with, up to four, and how many there are.
func hex4(s []byte) (u rune, n int) {
	for _, c := range s[:min(4, len(s))] {
		switch {
		case c >= '0' && c <= '9':
			u = u*16 + rune(c-'0')
		case c >= 'a' && c <= 'f':
			u = u*16 + rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			u = u*16 + rune(c-'A'+10)
		default:
			return u, n
		}
		n++
	}
	return u, n
}

// decimal parses `-?(0|[1-9][0-9]*)` as a sign and magnitude, but `-0`. It
// returns codeSyntax if b isn't one, and codeOutOfRange past 2^64 - 1.
func decimal(b []byte) (neg bool, mag uint64, c code) {
	d := b
	if len(d) > 0 && d[0] == '-' {
		neg, d = true, d[1:]
	}
	switch {
	case len(d) == 1 && d[0] == '0':
		if neg {
			return false, 0, codeSyntax
		}
		return false, 0, 0
	case len(d) == 0 || d[0] < '1' || d[0] > '9':
		return false, 0, codeSyntax
	}
	for _, x := range d {
		if x < '0' || x > '9' {
			return false, 0, codeSyntax
		}
	}
	mag, c = magnitude(d)
	return neg, mag, c
}

// magnitude returns the value of the decimal digits d, or codeOutOfRange past 2^64 - 1. Nineteen
// digits always fit, so they take no overflow checks.
func magnitude(d []byte) (mag uint64, c code) {
	if len(d) <= 19 {
		for _, x := range d {
			mag = mag*10 + uint64(x-'0')
		}
		return mag, 0
	}
	for _, x := range d {
		hi, lo := bits.Mul64(mag, 10)
		sum, carry := bits.Add64(lo, uint64(x-'0'), 0)
		if hi != 0 || carry != 0 {
			return 0, codeOutOfRange
		}
		mag = sum
	}
	return mag, 0
}

// intBits returns the little-endian bits of an integer of kind k, if it's in range.
func intBits(k meta.Kind, neg bool, mag uint64) (uint64, bool) {
	var width uint
	switch k {
	case meta.KindS8, meta.KindU8:
		width = 8
	case meta.KindS16, meta.KindU16:
		width = 16
	case meta.KindS32, meta.KindU32:
		width = 32
	default:
		width = 64
	}
	if isSigned(k) {
		lim := uint64(1) << (width - 1)
		if neg {
			return -mag, mag <= lim
		}
		return mag, mag < lim
	}
	return mag, (mag == 0 || !neg) && (width == 64 || mag>>width == 0)
}

func isInt(k meta.Kind) bool { return k >= meta.KindS8 && k <= meta.KindU64 }

// key is a map key, ordered as spec/schema.md orders a map's entries.
type key = order.Key

func isSigned(k meta.Kind) bool {
	return k == meta.KindS8 || k == meta.KindS16 || k == meta.KindS32 || k == meta.KindS64
}

// This compiles only if order gives each key kind the schema's number.
var _ = map[bool]int{false: 0, order.Bool == order.Kind(meta.KindBool) &&
	order.S8 == order.Kind(meta.KindS8) && order.U8 == order.Kind(meta.KindU8) &&
	order.S16 == order.Kind(meta.KindS16) && order.U16 == order.Kind(meta.KindU16) &&
	order.S32 == order.Kind(meta.KindS32) && order.U32 == order.Kind(meta.KindU32) &&
	order.S64 == order.Kind(meta.KindS64) && order.U64 == order.Kind(meta.KindU64) &&
	order.Char == order.Kind(meta.KindChar) && order.String == order.Kind(meta.KindString): 1}

// scalarKey returns the key of kind k whose bytes start b, a string's into mem.
func scalarKey(k meta.Kind, mem, b []byte) key { return order.Read(order.Kind(k), mem, b) }

// keyText returns k's JSON member text, unescaped, using buf for any but a string.
func keyText(k key, buf *[21]byte) []byte {
	switch {
	case k.Kind == order.String:
		return k.S
	case k.Kind == order.Bool && k.N != 0:
		return append(buf[:0], "true"...)
	case k.Kind == order.Bool:
		return append(buf[:0], "false"...)
	case k.Kind == order.Char:
		return utf8.AppendRune(buf[:0], rune(k.N))
	case k.Kind.Signed():
		return strconv.AppendInt(buf[:0], int64(k.N), 10)
	}
	return strconv.AppendUint(buf[:0], k.N, 10)
}

func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

// firstRepeat returns the entry that first repeats the key of an earlier one, of the entries whose offsets are
// the words w, sorted by key and then by input order. before is the input order of two.
func firstRepeat(w []byte, keyOf func(uint32) key, before func(a, b uint32) bool) (uint32, bool) {
	n := uint32(len(w) / 4)
	best, found := uint32(0), false
	for i := uint32(1); i < n; i++ {
		if order.Compare(keyOf(order.Word(w, i-1)), keyOf(order.Word(w, i))) == 0 && (!found || before(order.Word(w, i), best)) {
			best, found = order.Word(w, i), true
		}
	}
	return best, found
}
