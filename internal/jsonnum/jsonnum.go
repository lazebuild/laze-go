// Package jsonnum writes numbers as laze's JSON mapping writes them (laze spec/json.md), for the
// JSON codec and for a template's JSON holes, and reads floats for the codec and for programs.
package jsonnum

import (
	"bytes"
	"math"
	"slices"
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

// longText is the longest text that strconv reads right. It reads an exponent of 100000 or more as
// its first 5 digits, 10000 or more, which so few digits can't make up for.
const longText = 9000

// ParseFloat returns the float of bits 32 or 64 nearest to text, ties to even, or an infinity past
// the largest. text is digits with an optional point, sign and exponent.
//
// strconv.ParseFloat needs a string. Nothing keeps it, so the conversion copies text to the stack
// when it is short, as numbers are, and allocates only past the compiler's small buffer.
func ParseFloat(text []byte, bits int) float64 {
	if len(text) > longText {
		text = pointFirst(text)
	}
	x, _ := strconv.ParseFloat(string(text), bits)
	return x
}

// pointFirst returns text with its point before its first digit that is not 0, so an exponent of more
// than 3 digits is a zero or an infinity.
func pointFirst(text []byte) []byte {
	mantissa, power, _ := bytes.Cut(bytes.ToLower(text), []byte{'e'})
	exp := int64(0)
	for _, c := range bytes.TrimLeft(power, "+-") {
		exp = min(exp*10+int64(c-'0'), 1<<40)
	}
	if bytes.HasPrefix(power, []byte{'-'}) {
		exp = -exp
	}
	whole, frac, _ := bytes.Cut(bytes.TrimLeft(mantissa, "+-"), []byte{'.'})
	all := slices.Concat(whole, frac)
	digits := bytes.TrimLeft(all, "0")
	exp += int64(len(whole) - (len(all) - len(digits)))
	sign := "0."
	if text[0] == '-' {
		sign = "-0."
	}
	out := append([]byte(sign), digits...)
	return strconv.AppendInt(append(out, 'e'), max(-9999, min(exp, 9999)), 10)
}
