package maps

import (
	"math"
	"math/rand/v2"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
)

// fill builds a map of keys staged in a random order, twice, the second time each to its index
// plus one, and sets it, then checks the map holds each key once with its value.
func fill[K comparable, B any, PB interface {
	*B
	Set(K, uint8) error
	Finish() (M, error)
}, M interface {
	Get(K) (uint8, bool)
	Len() uint32
}](t *testing.T, r *rand.Rand, b B, set func(M), keys []K) {
	t.Helper()
	for _, i := range r.Perm(len(keys)) {
		lazetest.Check(PB(&b).Set(keys[i], 0))
	}
	for _, i := range r.Perm(len(keys)) {
		lazetest.Check(PB(&b).Set(keys[i], uint8(i+1)))
	}
	m := lazetest.Must(PB(&b).Finish())
	set(m)
	if m.Len() != uint32(len(keys)) {
		t.Errorf("%T: %d entries, want %d", m, m.Len(), len(keys))
	}
	for i, k := range keys {
		if v, ok := m.Get(k); !ok || v != uint8(i+1) {
			t.Errorf("%T: get %v: %d %v", m, k, v, ok)
		}
	}
}

// TestMapKeys builds a map of each key kind in random orders. Validate checks the entries ascend
// as the spec orders keys, which the generated search must agree with.
func TestMapKeys(t *testing.T) {
	strs := []string{"", "a", "ab", "abc", "abd", "b", "\u007f", "\u0080", "é", "日本", "日本語", "\U0010ffff"}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20 {
		a := new(laze.Arena)
		x := lazetest.Must(NewKeys(a))
		fill(t, r, BuildBoolUint8Map(a), x.SetB, []bool{false, true})
		fill(t, r, BuildInt8Uint8Map(a), x.SetS8, []int8{math.MinInt8, -2, -1, 0, 1, math.MaxInt8})
		fill(t, r, BuildUint8Uint8Map(a), x.SetU8, []uint8{0, 1, 0x7f, 0x80, math.MaxUint8})
		fill(t, r, BuildInt16Uint8Map(a), x.SetS16, []int16{math.MinInt16, -256, -1, 0, 255, math.MaxInt16})
		fill(t, r, BuildUint16Uint8Map(a), x.SetU16, []uint16{0, 0xff, 0x100, 0x7fff, 0x8000, math.MaxUint16})
		fill(t, r, BuildInt32Uint8Map(a), x.SetS32, []int32{math.MinInt32, -1 << 16, -1, 0, 1 << 16, math.MaxInt32})
		fill(t, r, BuildUint32Uint8Map(a), x.SetU32, []uint32{0, 1, 1<<31 - 1, 1 << 31, math.MaxUint32})
		fill(t, r, BuildInt64Uint8Map(a), x.SetS64, []int64{math.MinInt64, -1 << 32, -1, 0, 1 << 32, math.MaxInt64})
		fill(t, r, BuildUint64Uint8Map(a), x.SetU64, []uint64{0, 1, 1<<63 - 1, 1 << 63, math.MaxUint64})
		fill(t, r, BuildRuneUint8Map(a), x.SetC, []rune{0, 'a', 0x7f, 0x80, 0xd7ff, 0xe000, 0xffff, 0x10ffff})
		fill(t, r, BuildStringUint8Map(a), x.SetS, strs)
		rb := BuildStringKeysRItem1Map(a)
		for _, i := range r.Perm(len(strs)) {
			lazetest.Must(rb.Insert(strs[i])).SetN(uint8(i))
		}
		x.SetR(lazetest.Must(rb.Finish()))
		rm := x.R()
		if rm.Len() != uint32(len(strs)) {
			t.Errorf("r: %d entries", rm.Len())
		}
		for i, k := range strs {
			if v, ok := rm.Get(k); !ok || v.N() != uint8(i) {
				t.Errorf("r: get %q", k)
			}
		}
		if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, x.VALUE()); err != nil {
			t.Fatal(err)
		}
		c := lazetest.Must(laze.Copy(new(laze.Arena), x.VALUE()))
		if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, c); err != nil {
			t.Fatal(err)
		}
		out, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, x.VALUE())
		if err != nil {
			t.Fatal(err)
		}
		v, err := new(lazejson.Codec).Unmarshal(TypeKeys, out, new(laze.Arena))
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, v); string(again) != string(out) {
			t.Fatalf("%s decodes and encodes as %s", out, again)
		}
	}
}
