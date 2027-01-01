package order

import (
	"math/rand/v2"
	"slices"
	"testing"

	"laze.build/laze/internal/offsets"
)

// TestSort checks both of Sort's paths, insertion sort below 16 words and heapsort above,
// against slices.Sort.
func TestSort(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for n := range 64 {
		want := make([]uint32, n)
		w := make([]byte, 4*n)
		for i := range want {
			want[i] = r.Uint32N(16)
			SetWord(w, uint32(i), want[i])
		}
		slices.Sort(want)
		Sort(w, func(a, b uint32) bool { return a < b })
		for i, x := range want {
			if Word(w, uint32(i)) != x {
				t.Fatalf("n=%d: word %d is %d, want %d", n, i, Word(w, uint32(i)), x)
			}
		}
	}
}

func TestKeepLast(t *testing.T) {
	keys := []uint64{1, 1, 2, 3, 3, 3, 5}
	w := make([]byte, 4*len(keys))
	for i := range keys {
		SetWord(w, uint32(i), uint32(i))
	}
	n := KeepLast(w, func(i uint32) Key { return Key{Kind: offsets.KindU64, N: keys[i]} })
	var got []uint32
	for i := range n {
		got = append(got, Word(w, i))
	}
	if !slices.Equal(got, []uint32{1, 2, 5, 6}) {
		t.Errorf("kept %v", got)
	}
}

func TestCompare(t *testing.T) {
	b := []byte{0xff, 0, 0, 0, 0, 0, 0, 0}
	if Compare(Read(offsets.KindS8, nil, b), Read(offsets.KindS8, nil, []byte{1})) >= 0 {
		t.Error("s8 -1 not below 1")
	}
	if Compare(Read(offsets.KindU8, nil, b), Read(offsets.KindU8, nil, []byte{1})) <= 0 {
		t.Error("u8 255 not above 1")
	}
	mem := []byte("abab")
	s := func(p, n uint32) Key {
		return Read(offsets.KindString, mem, []byte{byte(p), 0, 0, 0, byte(n), 0, 0, 0})
	}
	if Compare(s(0, 1), s(0, 2)) >= 0 || Compare(s(0, 2), s(2, 2)) != 0 {
		t.Error("string order")
	}
}
