// Package valid is what the runtime and package lazewasm need of package laze's validator that its
// API does not give. Package laze sets its functions when it is loaded.
package valid

import (
	"errors"

	"laze.build/laze/internal/arena"
)

// Work returns the memory of w, a *laze.Work, for an operation that starts in it.
var Work func(w any) *arena.Work

// ErrArena is the error of a validation whose work has no room for its claims. It says nothing about
// the value, which a work of a larger Max validates.
var ErrArena = errors.New("laze: too large")

// Claims is the memory a validation marks the bytes it has seen in.
type Claims interface {
	// Grow returns at least n bytes, which start with the bytes it last returned, or false if there
	// is no room for them.
	Grow(n int) ([]byte, bool)
}

// These validate a value of node index of l, a *laze.Linked: In the value at off, and List the list
// or map whose n elements or entries are at ptr. They mark the bytes they have seen in claims, at
// most 2 bits for each byte the value spans. The validator is kept in work.
//
// They return the value's size and its span, the bytes from the start of its lowest region to the
// end of its highest. A failure is a *laze.ValidateError or ErrArena.
var (
	In   func(l any, index uint32, mem []byte, off uint32, work *arena.Work, claims Claims) (size, span uint64, err error)
	List func(l any, index uint32, mem []byte, ptr, n uint32, work *arena.Work, claims Claims) (size, span uint64, err error)
)

// These return the size and span that In and List gave a value when it validated. They mark nothing.
var (
	Measure     func(l any, index uint32, mem []byte, off uint32, work *arena.Work) (size, span uint64)
	MeasureList func(l any, index uint32, mem []byte, ptr, n uint32, work *arena.Work) (size, span uint64)
)

// IsContained validates the value at off of mem, of node index of l, a *laze.Linked, as
// laze.Validate does, and reports whether it is contained in mem (laze spec/layout.md Contained
// values): it is at laze.Reserved, and every byte of mem that it does not use is 0.
var IsContained func(l any, index uint32, mem []byte, off uint32, work *arena.Work) (bool, error)

// Move moves mem, a valid contained value of node index of l, a *laze.Linked, to the zero value at off
// of dst, and adds what it points to to dst. It fails with ErrArena if dst has no room.
var Move func(l any, index uint32, mem []byte, dst *arena.Arena, off uint32) error

// Contained returns an arena that is a contained value of an argument of node index of l, a
// *laze.Linked. Its laze.ArgKind is kind: ArgValue or ArgBox with its value at ptr of from, or
// ArgList with its n elements or entries there. The arena is from if the argument is contained in
// it. Otherwise, or if the argument shares memory, it is dst, which it empties and copies the
// argument into. It fails with laze.Validate's error, or with ErrArena if work or dst has no room.
var Contained func(l any, index uint32, kind uint8, from *arena.Arena, ptr, n uint32, work *arena.Work, dst *arena.Arena) (*arena.Arena, error)
