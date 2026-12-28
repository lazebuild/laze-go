// Package jsonnum writes numbers as laze's JSON mapping writes them (laze spec/json.md), for the
// JSON codec and for a template's JSON holes, and reads floats for the codec and for programs.
package jsonnum

import (
	"cmp"
	"math"
	"math/bits"
	"strconv"
)

// SafeMax is the largest magnitude an integer is written as a number, 2^53 - 1.
const SafeMax = 1<<53 - 1

// AppendInt appends the integer of magnitude m, negative if neg, as a number up to 2^53 - 1, and
// otherwise as a string.
func AppendInt(dst []byte, neg bool, m uint64) []byte {
	if m > SafeMax {
		dst = append(dst, '"')
	}
	if neg {
		dst = append(dst, '-')
	}
	dst = strconv.AppendUint(dst, m, 10)
	if m > SafeMax {
		dst = append(dst, '"')
	}
	return dst
}

// AppendFloat appends x as ECMAScript's Number::toString does for its width, bits 32 or 64, or a
// string for NaN or an infinity. It is jsontext.AppendFloat's algorithm.
func AppendFloat(dst []byte, x float64, bits int) []byte {
	switch {
	case math.IsNaN(x):
		return append(dst, `"NaN"`...)
	case math.IsInf(x, 1):
		return append(dst, `"Infinity"`...)
	case math.IsInf(x, -1):
		return append(dst, `"-Infinity"`...)
	}
	f, a := byte('f'), math.Abs(x)
	if bits == 64 && a != 0 && (a < 1e-6 || a >= 1e21) ||
		bits == 32 && a != 0 && (float32(a) < 1e-6 || float32(a) >= 1e21) {
		f = 'e'
	}
	out := strconv.AppendFloat(dst, x, f, -1, bits)
	if n := len(out); f == 'e' && out[n-4] == 'e' && out[n-3] == '-' && out[n-2] == '0' {
		out[n-2] = out[n-1]
		out = out[:n-1]
	}
	return out
}

// maxLead is the most significant digits that ParseFloat gives strconv. A uint64 holds them, and strconv reads
// so few at once.
const maxLead = 19

// ParseFloat returns the float of bits 32 or 64 nearest to text, ties to even, or an infinity past
// the largest. text is digits with an optional point, sign and exponent. It allocates nothing, and its time
// is linear in the length of text.
func ParseFloat(text []byte, bits int) float64 {
	// The magnitude is lead x 10^exp, or less than one unit of lead more if more is set.
	var lead uint64
	exp, n, more, point := int64(0), 0, false, false
	i := 0
	for ; i < len(text) && text[i]|0x20 != 'e'; i++ {
		c := text[i]
		if c == '.' {
			point = true
		}
		if c < '0' {
			continue
		}
		if point {
			exp--
		}
		if n < maxLead {
			if lead = lead*10 + uint64(c-'0'); lead != 0 {
				n++
			}
		} else {
			exp++
			more = more || c != '0'
		}
	}
	mantissa := text[:i]
	if i < len(text) {
		e := int64(0)
		for _, c := range text[i+1:] {
			if c >= '0' {
				e = min(e*10+int64(c-'0'), 1<<40)
			}
		}
		if text[i+1] == '-' {
			e = -e
		}
		exp += e
	}
	x := scaled(lead, exp, bits)
	if more {
		// The floats of both ends are the same, or two in a row.
		if y := scaled(lead+1, exp, bits); x != y && pastHalf(mantissa, exp+maxLead, x, bits) {
			x = y
		}
	}
	if text[0] == '-' {
		return -x
	}
	return x
}

// tens are the powers of 10 that a float64 holds exactly.
var tens = [23]float64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22}

// scaled returns the float of bits nearest to m x 10^exp, or an infinity past the largest.
//
// The compiler converts up to 32 bytes to a string on the stack, which these fit in. strconv allocates an error
// for a number past the largest float, so that is found first.
func scaled(m uint64, exp int64, bits int) float64 {
	// A float holds each of the two exactly, so one operation rounds once.
	if bits == 64 && m < 1<<53 && -22 <= exp && exp <= 22 {
		if exp < 0 {
			return float64(m) / tens[-exp]
		}
		return float64(m) * tens[exp]
	}
	if m == 0 {
		return 0
	}
	var b [32]byte
	t := strconv.AppendUint(b[:0], m, 10)
	if overflows(m, len(t), exp, bits) {
		return math.Inf(1)
	}
	t = strconv.AppendInt(append(t, 'e'), max(-9999, exp), 10)
	x, _ := strconv.ParseFloat(string(t), bits)
	return x
}

// overflows reports whether m x 10^exp, where m has n digits, rounds to an infinity of bits: whether it is at
// least halfway from the largest float to the next power of 2.
func overflows(m uint64, n int, exp int64, bits int) bool {
	digits, half, scale := int64(309), uint64(1<<54-1), int64(970)
	if bits == 32 {
		digits, half, scale = 39, 1<<25-1, 103
	}
	if at := int64(n) + exp; at != digits {
		return at > digits
	}
	var a, b natural
	a.mul(0, m)
	a.scale(10, exp)
	b.mul(0, half)
	b.scale(2, scale)
	return a.compare(&b) >= 0
}

// halfDigits is more than the digits of any number halfway between two floats, which are at most 768.
const halfDigits = 800

// pastHalf reports whether a number rounds up from the float x of bits to the next: whether it is past
// halfway, or halfway and x is odd. The number is 0.digits x 10^exp, whose digits are those of mantissa from
// the first that is not 0.
func pastHalf(mantissa []byte, exp int64, x float64, bits int) bool {
	var a, half natural
	n, more := 0, false
	for _, c := range mantissa {
		switch {
		case c < '0' || n == 0 && c == '0':
		case n < halfDigits:
			a.mul(10, uint64(c-'0'))
			n++
		default:
			more = more || c != '0'
		}
	}
	// x is m x 2^e.
	m, width, e := math.Float64bits(x), 52, -1075
	if bits == 32 {
		m, width, e = uint64(math.Float32bits(float32(x))), 23, -150
	}
	if biased := int(m >> width); biased > 0 {
		m, e = m&(1<<width-1)|1<<width, e+biased
	} else {
		e++
	}
	half.mul(0, 2*m+1)
	// Each side is a whole number once the other has its negative powers.
	a.scale(10, exp-int64(n))
	half.scale(10, int64(n)-exp)
	half.scale(2, int64(e-1))
	a.scale(2, int64(1-e))
	c := a.compare(&half)
	return c > 0 || c == 0 && (more || m&1 == 1)
}

// natural is a natural number of at most 4096 bits, in words from the lowest: more than halfDigits digits
// and the least power of 2 of a float take.
type natural struct {
	words [64]uint64
	n     int
}

// mul makes a a x by + add.
func (a *natural) mul(by, add uint64) {
	for i := range a.n {
		high, low := bits.Mul64(a.words[i], by)
		low, carry := bits.Add64(low, add, 0)
		a.words[i], add = low, high+carry
	}
	if add != 0 {
		a.words[a.n] = add
		a.n++
	}
}

// scale makes a a x base^n if n is positive.
func (a *natural) scale(base uint64, n int64) {
	for n > 0 {
		by := uint64(1)
		for ; n > 0 && by <= math.MaxUint64/base; n-- {
			by *= base
		}
		a.mul(by, 0)
	}
}

func (a *natural) compare(b *natural) int {
	if a.n != b.n {
		return cmp.Compare(a.n, b.n)
	}
	for i := a.n - 1; i >= 0; i-- {
		if a.words[i] != b.words[i] {
			return cmp.Compare(a.words[i], b.words[i])
		}
	}
	return 0
}
