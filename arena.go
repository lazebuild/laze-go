package laze

import (
	"errors"
	"io"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
)

// Reserved is the size of the region at the start of every arena that never holds a value, which
// lets offset 0 mean null.
const Reserved = arena.Reserved

// ErrTooLarge is the error of an operation that needs more memory than its arena has free, and of a list
// or string of 2^28 bytes or more. The first says nothing about the value.
var ErrTooLarge = arena.ErrTooLarge

// ErrInvalidUTF8 is the error of a string to add that is not UTF-8.
var ErrInvalidUTF8 = errors.New("bad_utf8")

// ErrCostLimit is the error of an operation that needs more steps than its arena has left. It takes those that are.
var ErrCostLimit = errors.New("cost_limit")

// Arena is a block of memory of a fixed size and a count of steps, which are all that a request may use.
//
//	a := laze.NewArena(make([]byte, 64<<10), 5<<20)
//
// Values fill the block from the front, and stay until Truncate or Reset. An operation adds its result there.
// It works at the other end, and gives that back when it returns. If it fails, the values are what they were.
// The block never grows, and what doesn't fit fails with ErrTooLarge.
//
// The steps bound the work, because memory alone does not: a small rule or template can loop for a very long
// time in a few bytes. They are part of the arena because it is the one thing that reaches all that a request
// runs. A func that an operation calls works in the same arena. So a render that calls host code that renders again
// has one count of steps, and fails with ErrCostLimit past it.
//
// A func may add values and take steps. It can drop only the values that it added itself, and can't give itself more
// steps. What it added is its caller's once it returns, and is dropped if it fails. Calls nest at most 32 deep, which
// bounds the stack of the goroutine, and one more fails with ErrTooLarge.
//
// Code that only takes or gives bytes or values has no use of the arena: a sink, a source, the reader and the writer
// of lazejson, and the body of a loop over the violations of a check. While it runs, the arena has no room and makes
// no calls, and Truncate and Reset do nothing. Its values can be read. Such code uses Go's memory or another arena.
//
// A value is written in two steps. First what a field points to is allocated: a value with a generated
// NewX, a string with NewString, a list with a generated NewXList, or a list or map that a builder finishes.
// Then the field is set to its handle. Setting a field can't fail. It panics if the handle is of another arena, or
// of an allocation that failed. Two fields may be set to one handle, and share what it points to. Sharing is for
// values in memory: Validate and a call fail a value that shares with "overlap", and CopyAt gives each field
// bytes of its own.
//
// An arena is for one goroutine at a time, but any number may read the values of one that nothing is
// added to. Views hold its address, so do not copy it.
//
// The zero Arena has no memory and no steps. It is for an operation that takes an arena and needs nothing of it,
// such as lazeprogram.Instantiate of a set that imports no values.
type Arena arena.Arena

// NewArena returns an empty arena over memory, of less than 4 GiB, with steps for what runs in it.
//
// A step is a measure of work that is the same on every machine (laze spec/interface.md Steps). An operation takes one
// for each 8 bytes that it reads or writes: a decode and an encode for the JSON and the value, a copy and a validation
// for the value. So a call pays for its arguments and its result, which it checks. A check and a render also take one
// for each instruction that they run. What your own code reads, writes and adds takes none.
//
// For requests from senders that you don't trust, give 1<<20 steps, and 1<<6 more for each byte of memory: 5<<20 for
// 64 KiB, and 65<<20 for 1 MiB. That keeps the work in proportion to the largest request that fits.
//
// The size of memory is a limit, and what it costs is the bytes that requests use, as operations write no others. If
// it is large, make it once and keep it, since make clears all of a block that it uses again. Laze docs/api.md Large
// arenas shows how to map one instead.
func NewArena(memory []byte, steps uint64) *Arena {
	a := Arena(arena.Make(memory, steps))
	return &a
}

// OpenArena returns an arena whose values are b, of less than 4 GiB, such as those a value was sent as. They stay, and
// nothing can be added.
func OpenArena(b []byte) *Arena { return (*Arena)(arena.Open(b)) }

func (a *Arena) in() *arena.Arena { return (*arena.Arena)(a) }

// Reset empties the arena, for the next request, and gives back the steps that NewArena gave it.
// In code that is called, it drops only what that code added, and gives no steps back.
func (a *Arena) Reset() { a.in().Reset() }

// Steps returns how many steps are left.
func (a *Arena) Steps() uint64 { return a.in().Steps() }

// Bytes returns the arena's values, from offset 0 to Len, without copying.
func (a *Arena) Bytes() []byte { return a.in().Bytes() }

// Len returns the end of the values. That of an empty arena is Reserved, and that of one without memory is 0.
func (a *Arena) Len() uint32 { return a.in().Len() }

// Truncate drops the values from n on, where n is an earlier Len. A func that needs values only while it runs,
// such as the result of a func that it calls, gives them back with it. Values that the code didn't add stay, and
// those before them. Truncate panics if n is above Len.
func (a *Arena) Truncate(n uint32) {
	if n > a.Len() {
		panic("laze: truncation past the values")
	}
	a.in().Truncate(n)
}

// New allocates size zeroed bytes aligned to align, a power of two, and returns their view.
func (a *Arena) New(size, align uint32) (View, error) {
	off, ok := a.in().Alloc(size, align)
	if !ok {
		return View{}, ErrTooLarge
	}
	return View{a, off}, nil
}

// NewString allocates a copy of s. It fails with ErrInvalidUTF8 if s is not UTF-8.
func (a *Arena) NewString(s string) (String, error) {
	if !utf8.ValidString(s) {
		return String{}, ErrInvalidUTF8
	}
	l, err := newBytes(a, s)
	return String(l), err
}

// NewText allocates the text that write writes to w, such as the page of a render, of at most most bytes:
//
//	page, err := a.NewText(32<<10, func(w io.Writer) error { return site.Home(ctx, a, order, w, reports) })
//
// The bytes are taken from what is free while write runs, and what the text doesn't use is given back. write runs as
// a call, and w is a sink that it was given. Other values that it adds stay, before the text.
//
// NewText fails with the error of write, with ErrTooLarge if most bytes are not free or the text is longer, and with
// ErrInvalidUTF8 if it is not UTF-8. Don't use w after write returns.
func (a *Arena) NewText(most uint32, write func(w io.Writer) error) (String, error) {
	in := a.in()
	end := in.End()
	if most > arena.MaxListBytes || int(most) > len(in.Free()) {
		return String{}, ErrTooLarge
	}
	defer in.SetEnd(end)
	in.SetEnd(end - most)
	c := in.Enter()
	if c == nil {
		return String{}, ErrTooLarge
	}
	defer in.Leave(c)
	c.Text = arena.Text{B: in.Buf()[end-most : end-most : end]}
	w := &stateOf(c).streams[0].w
	*w = arena.Writer{Stream: in.NewStream(), To: &c.Text}
	defer func() { *w = arena.Writer{} }()
	err := write(w)
	text := c.Text.B
	switch {
	case c.Err != nil:
		return String{}, c.Err
	case err != nil:
		return String{}, err
	case !utf8.Valid(text):
		return String{}, ErrInvalidUTF8
	}
	c.OK = true
	at := in.Len()
	in.SetLen(at + uint32(copy(in.Buf()[at:], text)))
	return String{a, at, uint32(len(text))}, nil
}

// NewBytes allocates a copy of b as a list of u8, the handle that a generated list of u8 wraps.
func (a *Arena) NewBytes(b []byte) (List, error) { return newBytes(a, b) }

func newBytes[S string | []byte](a *Arena, s S) (List, error) {
	if len(s) > arena.MaxListBytes {
		return List{}, ErrTooLarge
	}
	l, err := a.NewList(uint32(len(s)), 1, 1)
	if len(s) > 0 && err == nil {
		copy(a.in().Mem(l.ptr), s)
	}
	return l, err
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
