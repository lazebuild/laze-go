package laze

import (
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/order"
)

// Key is how FinishMap reads and orders a map's keys. Bool keys are KeyU8 and char keys are KeyU32.
type Key uint8

const (
	KeyString = Key(order.String)
	KeyU8     = Key(order.U8)
	KeyU16    = Key(order.U16)
	KeyU32    = Key(order.U32)
	KeyU64    = Key(order.U64)
	KeyS8     = Key(order.S8)
	KeyS16    = Key(order.S16)
	KeyS32    = Key(order.S32)
	KeyS64    = Key(order.S64)
)

// Builder builds a list or map of a length not known yet. It stages elements on its arena's top,
// and Finish copies them into the arena's values in one allocation, which a list or map field is
// then set to.
//
// Builders nest last in, first out. A builder of a list in a staged element, or any builder
// started after b, finishes before b's next call. A call out of turn panics, and so does one after
// Finish. A Builder holds its position, so it must not be copied, and it is stale after
// Arena.Reset or a Truncate.
//
// Discard ends a builder without finishing it. Code that may return early defers it:
//
//	b := a.Build(size, align)
//	defer b.Discard()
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
	if align == 0 || align&(align-1) != 0 {
		panic("laze: alignment not a power of two")
	}
	return Builder{arena: a, base: a.in().TopLen(), size: size, align: align}
}

// Arena returns the builder's arena, where what a staged element points to is allocated.
func (b *Builder) Arena() *Arena { return b.arena }

func (b *Builder) check() *arena.Arena {
	if b.arena == nil {
		panic("laze: builder not open")
	}
	a := b.arena.in()
	if uint64(a.TopLen()) != uint64(b.base)+uint64(b.n)*uint64(b.size) {
		panic("laze: builders out of order")
	}
	return a
}

// Append stages a zero element and returns its view. The view reads and writes through the arena's
// growth until Finish, after which it is stale. A staged element is not part of a value until
// Finish.
func (b *Builder) Append() (View, error) {
	a := b.check()
	if (uint64(b.n)+1)*uint64(b.size) > arena.MaxListBytes {
		return View{}, ErrTooLarge
	}
	d, ok := a.PushTop(b.size)
	if !ok {
		return View{}, ErrTooLarge
	}
	b.n++
	return View{b.arena, -d}, nil
}

// Finish copies the staged elements, in order, into one allocation, ends the builder, and returns
// the list.
func (b *Builder) Finish() (List, error) {
	a := b.check()
	p, ok := a.CopyDown(b.base, b.n, b.size, b.align)
	return b.end(a, p, b.n, ok)
}

// FinishMap is Finish for a map: it sorts the staged entries by their key, of kind k at offset 0.
// Of entries with equal keys only the last staged is kept, whole. An earlier one's value stays in
// the arena, pointed to by nothing.
func (b *Builder) FinishMap(k Key) (List, error) {
	if k < KeyS8 || k > KeyU64 && k != KeyString {
		panic("laze: map key kind")
	}
	a := b.check()
	keyOf := func(d uint32) order.Key { return order.Read(order.Kind(k), a.Bytes(), a.TopAt(d)) }
	ascending := true
	for i := uint32(1); i < b.n && ascending; i++ {
		ascending = order.Compare(keyOf(b.base+i*b.size), keyOf(b.base+(i+1)*b.size)) < 0
	}
	if ascending {
		return b.Finish()
	}
	perm, ok := a.PushTop(4 * b.n)
	if !ok {
		return b.end(a, 0, 0, false)
	}
	words := a.TopAt(perm)[:4*b.n]
	for i := range b.n {
		order.SetWord(words, i, b.base+(i+1)*b.size)
	}
	order.Sort(words, func(x, y uint32) bool {
		c := order.Compare(keyOf(x), keyOf(y))
		return c < 0 || c == 0 && x < y
	})
	n := order.KeepLast(words, keyOf)
	p, ok := a.Gather(perm, n, b.size, b.align)
	return b.end(a, p, n, ok)
}

// Discard ends the builder without a list. It drops the staged elements, and those of any builder
// started after b and still open. What they point to stays in the arena's values, pointed to by
// nothing. After Finish or another Discard it does nothing, so it can be deferred.
func (b *Builder) Discard() {
	if b.arena == nil {
		return
	}
	if a := b.arena.in(); a.TopLen() > b.base {
		a.TruncateTop(b.base)
	}
	b.arena = nil
}

// end pops the staged elements and ends the builder, with the list of the n elements at p, or, if
// not ok, ErrTooLarge.
func (b *Builder) end(a *arena.Arena, p, n uint32, ok bool) (List, error) {
	l := List{b.arena, p, n}
	a.TruncateTop(b.base)
	b.arena = nil
	if !ok {
		return List{}, ErrTooLarge
	}
	return l, nil
}
