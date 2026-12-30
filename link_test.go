package laze_test

import (
	"encoding/binary"
	"math"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// A scalar in memory and in an Arg are the same value, an integer sign-extended.
func TestBits(t *testing.T) {
	l, err := lazetest.Build(`{"$schema":"laze:schema","$package":"example:bits","r":{"$type":"record",
		"bool":"bool","u8":"u8","s8":"s8","s16":"s16","u32":"u32","s32":"s32","s64":"s64","char":"char"}}`, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := l.Lookup("r")
	field := func(name string) laze.Type {
		f, _ := lazetest.FieldOf(r, name)
		return laze.Type{Linked: r.Linked, Index: f.Type()}
	}
	for name, all := range map[string][]int64{
		"bool": {0, 1}, "u8": {0, 255}, "s8": {-1, math.MinInt8, 5}, "s16": {-1, math.MinInt16}, "u32": {math.MaxUint32},
		"s32": {-1, math.MinInt32}, "s64": {-1, math.MinInt64}, "char": {'é', 0x10ffff},
	} {
		ty := field(name)
		b := make([]byte, 16)
		v := view(b, 8)
		for _, x := range all {
			binary.LittleEndian.PutUint64(b[8:], uint64(x))
			if bits := ty.At(v).Arg.Bits; !ty.ValidBits(bits) || bits != uint64(x) {
				t.Errorf("%s: %d reads as %d", name, x, int64(bits))
			}
		}
	}
	if field("char").ValidBits(0xd800) {
		t.Error("a surrogate is a char")
	}
}
