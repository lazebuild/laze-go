// Package arena is laze.Arena's implementation, with the methods that the other packages of the library
// use and laze.Arena doesn't export.
package arena

import (
	"encoding/binary"
	"errors"
	"math"
)

// Reserved is the size of the region at the start of every arena that never holds a value, which
// lets offset 0 mean null.
const Reserved = 8

// MaxListBytes is the Canonical ABI's limit on a list or string's byte length.
const MaxListBytes = 1<<28 - 1

// ErrTooLarge is laze.ErrTooLarge.
var ErrTooLarge = errors.New("too_large")

// Arena is a block of memory with two ends, whose offsets count from buf[0]. Values go from Reserved up to
// lo. What an operation works with is a stack that goes from len(buf) down to hi. The bytes between are
// free, and stale. An offset is one of a value if it is below lo, and of the stack if it is from hi on.
//
//	0        Reserved        lo                 hi                  len(buf)
//	| reserved | values ...  | free             | ... stack         |
type Arena struct {
	buf    []byte
	lo, hi uint32
	// base is the end of the values that code outside a call can't drop.
	base uint32
	// shut is where the stack starts while a is shut, and else 0. Then hi is lo.
	shut uint32
	// depth is how many calls run, and outside how many more are around an arena from Sub.
	depth, outside uint8
	// steps are left of the budget.
	steps, budget uint64
	// calls has the state of the call at each depth, from 1 on, each in the one before it.
	calls []*Call
	// Machine is what package lazeprogram keeps.
	Machine any
	_       [24]byte // up to a multiple of cacheLine
}

// cacheLine is the most bytes that a processor of today keeps together. An arena and its calls are written all the
// time, so none shares a line with what other goroutines use.
const cacheLine = 128

// MaxDepth is how deep calls nest in an arena, which bounds the native stack.
const MaxDepth = 32

// Make returns an empty arena over buf.
func Make(buf []byte, steps uint64) Arena {
	if len(buf) < Reserved {
		return Arena{steps: steps, budget: steps}
	}
	buf = buf[:min(uint64(len(buf)), math.MaxUint32)]
	clear(buf[:Reserved])
	end := uint32(len(buf))
	return Arena{buf: buf, base: Reserved, lo: Reserved, hi: end, steps: steps, budget: steps}
}

// Reuse makes a an empty arena over buf, as Make does, and keeps the states of its calls for the next.
func (a *Arena) Reuse(buf []byte, steps uint64) {
	calls, m := a.calls, a.Machine
	*a = Make(buf, steps)
	a.calls, a.Machine = calls, m
}

// Open returns a full arena whose values are b, which stay. It has one return and no branch, so a static
// initialiser that inlines it folds it.
func Open(b []byte) *Arena {
	return &Arena{buf: b, lo: uint32(len(b)), hi: uint32(len(b)), base: uint32(len(b))}
}

// Bytes returns the values.
func (a *Arena) Bytes() []byte { return a.buf[:a.lo:a.lo] }

// Buf returns the whole block.
func (a *Arena) Buf() []byte { return a.buf }

// Free returns the free bytes.
func (a *Arena) Free() []byte { return a.buf[a.lo:a.hi:a.hi] }

// Len returns the end of the values, and End the start of the stack.
func (a *Arena) Len() uint32 { return a.lo }
func (a *Arena) End() uint32 { return a.hi }

// SetLen ends the values at n, and SetEnd starts the stack at n. Both are for an earlier Len or End, or
// one within the free bytes.
func (a *Arena) SetLen(n uint32) { a.lo = n }
func (a *Arena) SetEnd(n uint32) { a.hi = n }

// Unshut runs f, a walk of a value, with the room that a has when it is not shut.
func (a *Arena) Unshut(f func() error) error {
	if a.shut == 0 {
		return f()
	}
	a.hi = a.shut
	defer func() { a.hi = a.lo }()
	return f()
}

// Truncate drops the values from n on, but for those that the code that runs can't drop.
func (a *Arena) Truncate(n uint32) {
	base, _ := a.kept()
	a.lo = max(n, base)
}

// Reset drops the values and the stack of the code that runs. It gives the whole budget back too, unless the
// code is called.
func (a *Arena) Reset() {
	a.lo, a.hi = a.kept()
	if a.depth == 0 && a.shut == 0 {
		a.steps = a.budget
	}
}

// Pop drops the stack of the code that runs.
func (a *Arena) Pop() { _, a.hi = a.kept() }

// kept returns the end of the values and the start of the stack that the code that runs can't drop.
func (a *Arena) kept() (base, top uint32) {
	switch {
	case a.shut != 0:
		return a.lo, a.lo
	case a.depth == 0:
		return a.base, uint32(len(a.buf))
	}
	c := a.calls[a.depth-1]
	return c.Start, c.top
}

// Mark is what an arena was before an operation. OK is whether the operation succeeded.
type Mark struct {
	len, end uint32
	OK       bool
}

// Mark starts an operation, and Release ends it. That gives back the stack that it took, and drops what was added
// since if it is not OK.
func (a *Arena) Mark() Mark { return Mark{len: a.lo, end: a.hi} }

func (a *Arena) Release(m *Mark) {
	a.hi = m.end
	if !m.OK {
		a.Truncate(m.len)
	}
}

// Steps returns how many steps are left.
func (a *Arena) Steps() uint64 { return a.steps }

// SetSteps leaves n steps, for an earlier Steps.
func (a *Arena) SetSteps(n uint64) { a.steps = n }

// StepBytes is how many bytes a step pays for, of a string, a text or a value (laze spec/interface.md Steps).
const StepBytes = 8

// PayBytes pays for n bytes, as Pay does.
func (a *Arena) PayBytes(n uint64) bool { return a.Pay((n + StepBytes - 1) / StepBytes) }

// Pay takes n steps, or returns false and takes all that are left if they are fewer.
func (a *Arena) Pay(n uint64) bool {
	if n > a.steps {
		a.steps = 0
		return false
	}
	a.steps -= n
	return true
}

// Alloc adds size zeroed bytes to the values, aligned to align, a power of two, and returns their offset,
// or false if they don't fit or are more than MaxListBytes. The padding is zeroed too, so stale bytes never reach a
// value.
func (a *Arena) Alloc(size, align uint32) (uint32, bool) {
	if align == 0 || align&(align-1) != 0 {
		panic("laze: alignment not a power of two")
	}
	mask := uint64(align) - 1
	start := (uint64(a.lo) + mask) &^ mask
	if start+uint64(size) > uint64(a.hi) || size > MaxListBytes || start == 0 {
		return 0, false
	}
	at := uint32(start)
	clear(a.buf[a.lo : at+size])
	a.lo = at + size
	return at, true
}

// Push pushes size zeroed bytes on the stack, aligned to align, a power of two, and returns their offset,
// or false if they don't fit. SetEnd pops them.
func (a *Arena) Push(size, align uint32) (uint32, bool) {
	if size > a.hi-a.lo {
		return 0, false
	}
	at := (a.hi - size) &^ (align - 1)
	if at < a.lo {
		return 0, false
	}
	clear(a.buf[at : at+size])
	a.hi = at
	return at, true
}

// Frame is what a walk of a value keeps of each value that it is in.
type Frame [frameSize]byte

const frameSize = 36

// PushFrame pushes a frame on the stack, to write, or returns nil if it doesn't fit.
func (a *Arena) PushFrame() *Frame {
	if a.hi-a.lo < frameSize {
		return nil
	}
	a.hi -= frameSize
	return (*Frame)(a.buf[a.hi:])
}

// PopFrame pops the frame that PushFrame pushed last, to read before the next push.
func (a *Arena) PopFrame() *Frame {
	a.hi += frameSize
	return (*Frame)(a.buf[a.hi-frameSize:])
}

// Put sets word i of f, and Word returns it.
func (f *Frame) Put(i int, w uint32) { binary.LittleEndian.PutUint32(f[4*i:], w) }
func (f *Frame) Word(i int) uint32   { return binary.LittleEndian.Uint32(f[4*i:]) }

// Mem returns the bytes from offset o to the end of the values or of the stack, whichever o is in. A free
// offset returns a slice that panics on use or slicing.
func (a *Arena) Mem(o uint32) []byte {
	if o < a.lo {
		return a.buf[o:a.lo]
	}
	return a.buf[a.hi:][o-a.hi:]
}

// CopyDown adds the n elements of size bytes that were pushed from base on to the values, at align and in
// the order they were pushed, and returns their offset, or false if they don't fit. With n == 0 it returns
// align.
func (a *Arena) CopyDown(base, n, size, align uint32) (uint32, bool) {
	if n == 0 {
		return align, true
	}
	p, ok := a.Alloc(n*size, align)
	for i := uint32(0); ok && i < n; i++ {
		copy(a.buf[p+i*size:p+(i+1)*size], a.buf[base-(i+1)*size:])
	}
	return p, ok
}

// Gather adds the elements of size bytes at the offsets in the n words at perm to the values, at align and
// in the order of the words, and returns their offset, or false if they don't fit. With n == 0 it returns
// align.
func (a *Arena) Gather(perm, n, size, align uint32) (uint32, bool) {
	if n == 0 {
		return align, true
	}
	p, ok := a.Alloc(n*size, align)
	for i := uint32(0); ok && i < n; i++ {
		copy(a.buf[p+i*size:p+(i+1)*size], a.buf[binary.LittleEndian.Uint32(a.buf[perm+4*i:]):])
	}
	return p, ok
}
