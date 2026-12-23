package jsonnum

import (
	"math"
	"strings"
	"testing"
)

// TestParseFloat checks numbers whose digits make up for their exponent, which strconv alone reads
// wrong past an exponent of 5 digits, and the bound where a float overflows.
func TestParseFloat(t *testing.T) {
	zeros := func(n int) string { return strings.Repeat("0", n) }
	for _, c := range []struct {
		text string
		want float64
	}{
		{"1" + zeros(9000) + "e-9000", 1},
		{"-15" + zeros(100_000) + "e-100001", -1.5},
		{"0." + zeros(200_000) + "25e200001", 2.5},
		{"1" + zeros(700_000) + "e-700000", 1},
		{"00" + zeros(10_000) + "7" + zeros(10_000) + ".0E-10000", 7},
		{"1" + zeros(65_000) + "e-100000", 0},
		{"0." + zeros(65_000) + "1e+100000", math.Inf(1)},
		{"-1" + zeros(9000), math.Inf(-1)},
		{"0." + zeros(9000) + "e99999999999999999999", 0},
		{"1e-99999999999999999999", 0},
		{"1.7976931348623158e308", math.MaxFloat64},
		{"1.7976931348623159e308", math.Inf(1)},
	} {
		if got := ParseFloat([]byte(c.text), 64); got != c.want {
			t.Errorf("%.20s... of %d bytes: %v, want %v", c.text, len(c.text), got, c.want)
		}
	}
}
