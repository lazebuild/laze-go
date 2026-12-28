package order

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"testing"
)

// TestSort checks Sort below 16 words, in one pass and by heapsort, against slices.SortStableFunc.
func TestSort(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for n := range 64 {
		for name, keyAt := range map[string]func(i int) uint64{
			"random": func(int) uint64 { return r.Uint64N(16) },
			"equal":  func(int) uint64 { return 1 },
			"down":   func(i int) uint64 { return uint64(n - i) },
		} {
			keys, want, w := make([]uint64, n), make([]uint32, n), make([]byte, 4*n)
			for i := range n {
				keys[i], want[i] = keyAt(i), uint32(i)
				SetWord(w, uint32(i), uint32(i))
			}
			slices.SortStableFunc(want, func(a, b uint32) int { return cmp.Compare(keys[a], keys[b]) })
			Sort(w, func(i uint32) Key { return Key{Kind: U64, N: keys[i]} })
			for i, x := range want {
				if Word(w, uint32(i)) != x {
					t.Fatalf("%d %s keys: word %d is %d, want %d", n, name, i, Word(w, uint32(i)), x)
				}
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
	n := KeepLast(w, func(i uint32) Key { return Key{Kind: U64, N: keys[i]} })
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
	if Compare(Read(S8, nil, b), Read(S8, nil, []byte{1})) >= 0 {
		t.Error("s8 -1 not below 1")
	}
	if Compare(Read(U8, nil, b), Read(U8, nil, []byte{1})) <= 0 {
		t.Error("u8 255 not above 1")
	}
	mem := []byte("abab")
	s := func(p, n uint32) Key {
		return Read(String, mem, []byte{byte(p), 0, 0, 0, byte(n), 0, 0, 0})
	}
	if Compare(s(0, 1), s(0, 2)) >= 0 || Compare(s(0, 2), s(2, 2)) != 0 {
		t.Error("string order")
	}
}
