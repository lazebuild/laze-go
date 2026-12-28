package jsonnum

import (
	"bytes"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"strconv"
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

// Numbers near halfway between two floats and at the bounds of floats read as strconv reads them, without an
// allocation.
func TestParseLongFloat(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	var texts [][]byte
	for i := range 4000 {
		// A float64 is halfway between two float32s if it is odd at the bit past them, and the float32s end
		// where it does.
		x := math.Float64frombits(r.Uint64() &^ (1 << 63))
		if i%2 == 0 {
			x = float64(math.Float32frombits(r.Uint32()&^(1<<31))) * (1 + 0x1p-24)
		}
		if math.IsNaN(x) || math.IsInf(x, 0) {
			continue
		}
		// The digits of x end past 800 with 0s. The next is a little past x, and the last a little before it.
		digits := strconv.AppendFloat(nil, x, 'e', 900, 64)
		k := bytes.IndexByte(digits, 'e')
		past := slices.Concat(digits[:k], []byte("1"), digits[k:])
		texts = append(texts, digits, past, slices.Concat([]byte("-"), digits[:30], digits[k:]))
		// Halfway between two float64s has the digits of both added and halved.
		if y := math.Nextafter(x, math.Inf(1)); !math.IsInf(y, 0) {
			sum := new(big.Float).SetPrec(2000).SetFloat64(x)
			half := sum.Mul(sum.Add(sum, new(big.Float).SetFloat64(y)), big.NewFloat(0.5)).Append(nil, 'e', 800)
			k := bytes.IndexByte(half, 'e')
			texts = append(texts, half, slices.Concat(half[:k], []byte("0001"), half[k:]), slices.Concat(half[:790], half[k:]))
		}
	}
	// Around the bounds of an infinity, of 0 and of the subnormal floats, and at each number of digits.
	for _, x := range []string{"1.7976931348623158079372897140530341507993", "3.4028235677973366163753939545814", "2.4703282292062327208299", "2.2250738585072014", "7.0064923216240853546", "1.17549435", "9007199254740993", "6.391797812843790512304"} {
		for n := 1; n <= len(x); n++ {
			for _, e := range []string{"", "e308", "E+308", "e38", "e-324", "e-308", "e-46", "e-45", "e-38", "e999", "e-999", "e99999999999999999999"} {
				texts = append(texts, []byte(strings.TrimSuffix(x[:n], ".")+e), []byte("-0.000"+strings.ReplaceAll(x[:n], ".", "")+e))
			}
		}
	}
	for _, bits := range []int{32, 64} {
		for _, text := range texts {
			want, _ := strconv.ParseFloat(string(text), bits)
			if got := ParseFloat(text, bits); got != want || math.Signbit(got) != math.Signbit(want) {
				t.Fatalf("%d bits of %s: %v, want %v", bits, text, got, want)
			}
		}
	}
	if n := testing.AllocsPerRun(1, func() {
		for _, text := range texts {
			ParseFloat(text, 64)
			ParseFloat(text, 32)
		}
	}); n != 0 {
		t.Errorf("%v allocations", n)
	}
}

func BenchmarkParseFloat(b *testing.B) {
	for _, text := range []string{"3.141592653589793", "3.14159265358979323846264338327950288419716939937510582097494459", "2.47032822920623272088284396434110686182e-324", "6.391797812843790512304e+306", "12.5"} {
		b.Run(strconv.Itoa(len(text)), func(b *testing.B) {
			for b.Loop() {
				ParseFloat([]byte(text), 64)
			}
		})
	}
}
