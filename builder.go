package laze

import (
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/order"
)

// Key is how FinishMap reads and orders a map's keys. Bool keys are KeyU8 and char keys are KeyU32.
type Key uint8

const (
	KeyString = Key(offsets.KindString)
	KeyU8     = Key(offsets.KindU8)
	KeyU16    = Key(offsets.KindU16)
	KeyU32    = Key(offsets.KindU32)
	KeyU64    = Key(offsets.KindU64)
	KeyS8     = Key(offsets.KindS8)
	KeyS16    = Key(offsets.KindS16)
	KeyS32    = Key(offsets.KindS32)
	KeyS64    = Key(offsets.KindS64)
)

// Builder builds a list or map of a length not known yet. It stages elements at the working end of its
// arena, and Finish copies them to the front in one allocation, which a list or map field is then set to.
//
// Builders nest last in, first out. A builder that is started after b, such as one of a list in an element
// of b, finishes before b's next call. A call out of turn panics, and so does one after Finish. A Builder
// must not be copied. What a builder that never finishes staged is given back by Reset, or when the operation
// that called the code returns, but not by Truncate.
//
// Code that an operation calls, such as a func, a sink, the func of NewText or the loop over the violations of a
// check, may start builders and finish them. There, a call of a builder that was started before the operation panics.
// Gather what such code finds in Go, and build the list after the operation.
//
// Append fails with ErrTooLarge, staging nothing, if the arena has no room for the element or the
// elements would reach 2^28 bytes. Finish fails with ErrTooLarge, ending the builder, if the arena
// has no room for the copy.
type Builder struct {
	arena                *Arena
	base, n, size, align uint32
}

// Build starts a builder of elements of size bytes at align, a power of two. A generated
// BuildXList calls it with the element's size and alignment.
func (a *Arena) Build(size, align uint32) Builder {
	return Builder{arena: a, base: a.in().End(), size: size, align: align}
}

// Arena returns the builder's arena, where what a staged element points to is allocated.
func (b *Builder) Arena() *Arena { return b.arena }

func (b *Builder) check() *arena.Arena {
	if b.arena == nil {
		panic("laze: builder not open")
	}
	a := b.arena.in()
	if a.End() != b.base-b.n*b.size {
		panic("laze: builders out of order")
	}
	return a
}

// Append stages a zero element and returns its view, which is stale after Finish.
func (b *Builder) Append() (View, error) {
	a := b.check()
	if (uint64(b.n)+1)*uint64(b.size) > arena.MaxListBytes {
		return View{}, ErrTooLarge
	}
	at, ok := a.Push(b.size, 1)
	if !ok {
		return View{}, ErrTooLarge
	}
	b.n++
	return View{b.arena, at}, nil
}

// Finish copies the staged elements, in order, into one allocation, ends the builder, and returns
// the list.
func (b *Builder) Finish() (List, error) {
	p, ok := b.check().CopyDown(b.base, b.n, b.size, b.align)
	return b.end(p, b.n, ok)
}

// FinishMap is Finish for a map: it sorts the staged entries by their key, of kind k at offset 0.
// Of entries with equal keys only the last staged is kept, whole. An earlier one's value stays in
// the arena, pointed to by nothing.
func (b *Builder) FinishMap(k Key) (List, error) {
	if k < KeyS8 || k > KeyU64 && k != KeyString {
		panic("laze: map key kind")
	}
	a := b.check()
	keyOf := func(at uint32) order.Key { return order.Read(offsets.Kind(k), a.Bytes(), a.Mem(at)) }
	ascending := true
	for i := uint32(1); i < b.n && ascending; i++ {
		ascending = order.Compare(keyOf(b.base-i*b.size), keyOf(b.base-(i+1)*b.size)) < 0
	}
	if ascending {
		return b.Finish()
	}
	perm, ok := a.Push(4*b.n, 1)
	if !ok {
		return b.end(0, 0, false)
	}
	words := a.Mem(perm)[:4*b.n]
	for i := range b.n {
		order.SetWord(words, i, b.base-(i+1)*b.size)
	}
	order.Sort(words, func(x, y uint32) bool {
		c := order.Compare(keyOf(x), keyOf(y))
		return c < 0 || c == 0 && x > y
	})
	n := order.KeepLast(words, keyOf)
	p, ok := a.Gather(perm, n, b.size, b.align)
	return b.end(p, n, ok)
}

// end pops the staged elements and ends the builder, with the list of the n elements at p, or, if
// not ok, ErrTooLarge.
func (b *Builder) end(p, n uint32, ok bool) (List, error) {
	l := List{b.arena, p, n}
	b.arena.in().SetEnd(b.base)
	b.arena = nil
	if !ok {
		return List{}, ErrTooLarge
	}
	return l, nil
}
