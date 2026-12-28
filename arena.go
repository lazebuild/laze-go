package laze

import (
	"errors"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
)

// Reserved is the size of the region at the start of every arena that never holds a value, which
// lets offset 0 mean null.
const Reserved = 8

// ErrTooLarge is the error of an allocation with no room in its arena, or of a list or string of
// 2^28 bytes or more. It is also the error of an operation that needs more than its Work.Memory, which
// says nothing about the value. errors.Is finds it in a *CallError and in a *lazejson.Error with the code
// "too_large".
var ErrTooLarge = errors.New("laze: too large")

// MaxSize is the most bytes an arena can hold.
const MaxSize uint32 = 1<<32 - 1

// Arena is a byte buffer of values. The zero Arena is ready to use, as MakeArena(nil, MaxSize).
//
// A value is written in two steps. First what a field points to is allocated: a value with a
// generated NewX, a string with NewString, bytes with NewBytes, a list with a generated NewXList,
// or a list or map that a builder finishes. Then the field is set to its handle. Only allocating
// can fail, with ErrTooLarge when the arena has no room, and a failed allocation takes no bytes.
// Setting a field can't fail, and panics if the handle is of another arena. Two fields may be set
// to one handle, and share what it points to. Sharing is for values in memory: Validate fails a
// value that shares with "overlap", and Copy gives each field bytes of its own.
//
// Views hold the Arena's address, so it must not move. Copies of an Arena share its bytes once it
// has a buffer, after MakeArena with a b of nonzero capacity or after its first value.
type Arena arena.Arena

// MakeArena returns an arena whose values are b, offsets counted from b[0], with cap(b) as free
// room. It grows past cap(b), by copying, up to maxSize bytes. maxSize also bounds the space
// Unmarshal stages a value in, beyond the value itself.
//
// An empty b allocates nothing until the first value, which reserves and zeroes the first
// Reserved bytes. Otherwise those bytes are b's. A full arena over b is
// MakeArena(b, uint32(len(b))), and a region b[start:end] is MakeArena(b[:start:end], end).
//
// MakeArena panics if len(b) is 1 to Reserved - 1, or maxSize is below max(len(b), Reserved).
func MakeArena(b []byte, maxSize uint32) Arena { return Arena(arena.Make(b, maxSize)) }

func (a *Arena) in() *arena.Arena { return (*arena.Arena)(a) }

// Bytes returns the arena's bytes, from offset 0 to Len. The slice aliases the arena until it
// grows.
func (a *Arena) Bytes() []byte { return a.in().Bytes() }

// Len returns the end of the values, which is 0 before the first.
func (a *Arena) Len() uint32 { return a.in().Len() }

// New allocates size zeroed bytes aligned to align, a power of two, and returns their view.
func (a *Arena) New(size, align uint32) (View, error) {
	off, ok := a.in().Alloc(size, align)
	if !ok {
		return View{}, ErrTooLarge
	}
	return View{a, off}, nil
}

// NewString allocates a copy of s. It panics if s is not valid UTF-8.
func (a *Arena) NewString(s string) (String, error) {
	if !utf8.ValidString(s) {
		panic("laze: string not valid UTF-8")
	}
	l, err := newBytes(a, s)
	return String(l), err
}

// NewBytes allocates a copy of b as a list of u8, the handle a field of a generated list of u8
// wraps.
func (a *Arena) NewBytes(b []byte) (List, error) { return newBytes(a, b) }

// Write appends b to the arena, as an io.Writer. An arena that only Write has added to holds what was
// written from Reserved to Len. It fails with ErrTooLarge if b doesn't fit.
func (a *Arena) Write(b []byte) (int, error) {
	at, ok := a.in().Alloc(uint32(min(uint64(len(b)), uint64(MaxSize))), 1)
	if !ok {
		return 0, ErrTooLarge
	}
	return copy(a.in().Bytes()[at:], b), nil
}

// newBytes allocates a copy of s, at pointer 1 when empty.
func newBytes[S string | []byte](a *Arena, s S) (List, error) {
	if len(s) == 0 {
		return List{a, 1, 0}, nil
	}
	if len(s) > arena.MaxListBytes {
		return List{}, ErrTooLarge
	}
	off, ok := a.in().Alloc(uint32(len(s)), 1)
	if !ok {
		return List{}, ErrTooLarge
	}
	copy(a.in().Bytes()[off:], s)
	return List{a, off, uint32(len(s))}, nil
}

// NewList allocates n zero elements of size bytes at align, a power of two. A generated NewXList
// calls it with the element's size and alignment.
func (a *Arena) NewList(n, size, align uint32) (List, error) {
	if n == 0 {
		return List{a, align, 0}, nil
	}
	if uint64(n)*uint64(size) > arena.MaxListBytes {
		return List{}, ErrTooLarge
	}
	off, ok := a.in().Alloc(n*size, align)
	if !ok {
		return List{}, ErrTooLarge
	}
	return List{a, off, n}, nil
}

// Reset drops every value past MakeArena's b, keeping the buffer.
func (a *Arena) Reset() { a.in().Reset() }

// Truncate drops the values from n on, where n is an earlier Len. It panics if n is above Len or
// below MakeArena's len(b).
func (a *Arena) Truncate(n uint32) { a.in().Truncate(n) }
