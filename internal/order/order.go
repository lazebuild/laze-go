// Package order orders map keys as spec/schema.md orders a map's entries, and sorts little-endian
// uint32 words, for the JSON codec and map builders.
package order

import (
	"bytes"
	"cmp"
	"encoding/binary"
)

// Kind is a key's kind, with the number the schema gives it. Bool orders as U8 and Char as U32.
type Kind uint8

const (
	Bool Kind = iota
	S8
	U8
	S16
	U16
	S32
	U32
	S64
	U64
	_ // f32
	_ // f64
	Char
	String
)

// Key is a map key: S's bytes for a string, else N, sign-extended for the signed kinds. The keys
// of one map share a kind.
type Key struct {
	Kind Kind
	N    uint64
	S    []byte
}

// Read returns the key of kind k whose bytes start b, a string's bytes in mem.
func Read(k Kind, mem, b []byte) Key {
	switch k {
	case String:
		p := binary.LittleEndian.Uint32(b)
		return Key{Kind: k, S: mem[p : p+binary.LittleEndian.Uint32(b[4:])]}
	case Bool, U8:
		return Key{Kind: k, N: uint64(b[0])}
	case U16:
		return Key{Kind: k, N: uint64(binary.LittleEndian.Uint16(b))}
	case Char, U32:
		return Key{Kind: k, N: uint64(binary.LittleEndian.Uint32(b))}
	case U64, S64:
		return Key{Kind: k, N: binary.LittleEndian.Uint64(b)}
	case S8:
		return Key{Kind: k, N: uint64(int64(int8(b[0])))}
	case S16:
		return Key{Kind: k, N: uint64(int64(int16(binary.LittleEndian.Uint16(b))))}
	case S32:
		return Key{Kind: k, N: uint64(int64(int32(binary.LittleEndian.Uint32(b))))}
	}
	panic("laze: map key kind")
}

// Signed reports whether k is a signed integer kind.
func (k Kind) Signed() bool { return k == S8 || k == S16 || k == S32 || k == S64 }

// Compare orders a against b, keys of one kind.
func Compare(a, b Key) int {
	switch {
	case a.Kind == String:
		return bytes.Compare(a.S, b.S)
	case a.Kind.Signed():
		return cmp.Compare(int64(a.N), int64(b.N))
	}
	return cmp.Compare(a.N, b.N)
}

// Word returns word i of w.
func Word(w []byte, i uint32) uint32 { return binary.LittleEndian.Uint32(w[4*i:]) }

// SetWord sets word i of w to x.
func SetWord(w []byte, i, x uint32) { binary.LittleEndian.PutUint32(w[4*i:], x) }

// SwapWords swaps words a and b of w.
func SwapWords(w []byte, a, b uint32) {
	x := Word(w, a)
	SetWord(w, a, Word(w, b))
	SetWord(w, b, x)
}

// Sort sorts the words of w by less, in place, with no allocation and no recursion. It is
// insertion sort below 16 words, and otherwise heapsort, O(n log n) at worst. Go can't view
// []byte as []uint32 without unsafe, so it works on bytes.
func Sort(w []byte, less func(a, b uint32) bool) {
	n := uint32(len(w) / 4)
	if n < 16 {
		for i := uint32(1); i < n; i++ {
			for j := i; j > 0 && less(Word(w, j), Word(w, j-1)); j-- {
				SwapWords(w, j, j-1)
			}
		}
		return
	}
	for root := n / 2; root > 0; root-- {
		sift(w, root-1, n, less)
	}
	for end := n - 1; end > 0; end-- {
		SwapWords(w, 0, end)
		sift(w, 0, end, less)
	}
}

func sift(w []byte, root, end uint32, less func(a, b uint32) bool) {
	for {
		child := 2*root + 1
		if child >= end {
			return
		}
		if child+1 < end && less(Word(w, child), Word(w, child+1)) {
			child++
		}
		if !less(Word(w, root), Word(w, child)) {
			return
		}
		SwapWords(w, root, child)
		root = child
	}
}

// KeepLast compacts the words w, sorted by key, to the last word of each run of equal keys, and
// returns how many it kept.
func KeepLast(w []byte, keyOf func(uint32) Key) uint32 {
	n := uint32(len(w) / 4)
	kept := uint32(0)
	for i := range n {
		if i+1 < n && Compare(keyOf(Word(w, i)), keyOf(Word(w, i+1))) == 0 {
			continue
		}
		SetWord(w, kept, Word(w, i))
		kept++
	}
	return kept
}
