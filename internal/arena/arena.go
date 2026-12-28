// Package arena is laze.Arena's implementation, with the methods the codec and copy use and
// laze.Arena doesn't export.
package arena

import (
	"encoding/binary"
	"math"
)

// Reserved is the size of the region at the start of every arena that never holds a value, which
// lets offset 0 mean null.
const Reserved = 8

// MaxListBytes is the Canonical ABI's limit on a list or string's byte length.
const MaxListBytes = 1<<28 - 1

// Arena is a double-ended byte buffer whose offsets are relative to buf[0]. Values bump up from
// Reserved to lo. Staging is a stack at the top, pushed and popped at hi, which moves down from
// len(buf). A top item is addressed by its distance from len(buf), which survives growth. Values
// and top together stay within max, where 0 means 2^32 - 1. Values below base are the caller's.
//
//	0        Reserved            lo                 hi                  len(buf)
//	| reserved | values ...      | free (stale)      | top: ... staged   |
//
// lo == 0 is an arena not yet opened, where hi is 0, len(buf) is 0 and the top is empty. The
// first value or top push opens it, taking cap(buf) up to max or allocating, and zeroes the
// header.
type Arena struct {
	buf               []byte
	lo, hi, base, max uint32
	// borrowed is whether the arena is the work arena of an operation in progress.
	borrowed bool
	hold     Hold
	// Scratch is state an operation that takes the arena as its work arena keeps from one call to
	// the next: laze.Validate's frame stack, made by its first call.
	Scratch any
	// Program is the state lazeprogram keeps in a work arena from one check or render to the
	// next: its machine, its JSON encoder and the arenas of a render's calls, made by the first.
	Program any
	// Frame is the first free frame of arguments that laze.Call keeps for the next call in the arena.
	Frame any
}

// Hold protects the values below n while a call that adds to the arena runs.
type Hold struct {
	n  uint32
	on bool
}

// Hold protects the arena's values from Reset and Truncate until Release. It returns the hold that it
// replaces, for Release to restore.
func (a *Arena) Hold() Hold {
	outer := a.hold
	a.hold = Hold{a.lo, true}
	return outer
}

// Release ends a hold, and restores outer.
func (a *Arena) Release(outer Hold) { a.hold = outer }

// Borrow marks the arena as the work arena of an operation. Until Return, allocating in it, dropping
// its values or borrowing it again panics.
func (a *Arena) Borrow() {
	a.Lendable()
	a.borrowed = true
}

// Return ends what Borrow started.
func (a *Arena) Return() { a.borrowed = false }

// Lendable panics if the arena is borrowed.
func (a *Arena) Lendable() {
	if a.borrowed {
		panic("laze: a work arena used while an operation runs in it")
	}
}

// Make is laze.MakeArena.
func Make(b []byte, maxSize uint32) Arena {
	n := len(b)
	if n > 0 && n < Reserved {
		panic("laze: bad arena length")
	}
	if uint64(maxSize) < uint64(max(n, Reserved)) {
		panic("laze: bad arena size")
	}
	a := Arena{buf: b[:0], lo: uint32(n), base: uint32(n), max: maxSize}
	if n > 0 {
		a.buf = b[:min(uint64(cap(b)), uint64(maxSize))]
		a.hi = uint32(len(a.buf))
	}
	return a
}

// Static returns a full arena over raw, whose first n bytes are values. It has one return and no
// branch, so a static initialiser that inlines it folds it.
func Static(raw []byte, n int) *Arena {
	return &Arena{buf: raw, lo: uint32(n), hi: uint32(n), base: uint32(n), max: uint32(n)}
}

func (a *Arena) limit() uint64 {
	if a.max == 0 {
		return math.MaxUint32
	}
	return uint64(a.max)
}

// Bytes returns the values, buf[:Len()].
func (a *Arena) Bytes() []byte { return a.buf[:a.lo:a.lo] }

// Len returns the end of the values.
func (a *Arena) Len() uint32 { return a.lo }

// Buf returns the whole buffer, which is the values, then free bytes up to the top.
func (a *Arena) Buf() []byte { return a.buf }

// SetLen ends the values at n, which Reserve returned room for.
func (a *Arena) SetLen(n uint32) { a.lo = n }

// Reset drops the values past the caller's and the top, keeping the buffer.
func (a *Arena) Reset() {
	a.Lendable()
	if a.hold.on {
		panic("laze: a Reset of the arena that a call appends to")
	}
	a.Rewind(a.base)
	a.hi = uint32(len(a.buf))
}

// Truncate drops the values from n on.
func (a *Arena) Truncate(n uint32) {
	a.Lendable()
	if n < max(a.base, a.hold.n) || n > a.lo || n > 0 && n < Reserved {
		panic("laze: truncation out of range")
	}
	a.Rewind(n)
}

// Rewind sets Len to n, an earlier Len. The top stays, which is empty if n is 0.
func (a *Arena) Rewind(n uint32) {
	if n == 0 {
		a.buf, a.hi = a.buf[:0], 0
	}
	a.lo = n
}

// Alloc returns the offset of size zeroed bytes aligned to align, a power of two, or false if
// they don't fit. The padding is zeroed too, so the stale bytes between lo and hi never reach a
// value.
func (a *Arena) Alloc(size, align uint32) (uint32, bool) {
	start, ok := a.Reserve(size, align)
	if !ok {
		return 0, false
	}
	clear(a.buf[a.lo : start+size])
	a.lo = start + size
	return start, true
}

// Reserve returns the aligned offset past the values where size bytes fit, growing the buffer to
// fit them. The values still end at lo. It reports false for more than MaxListBytes.
func (a *Arena) Reserve(size, align uint32) (uint32, bool) {
	if align == 0 || align&(align-1) != 0 {
		panic("laze: alignment not a power of two")
	}
	if size > MaxListBytes {
		return 0, false
	}
	mask := uint64(align) - 1
	start := (uint64(a.lo) + mask) &^ mask
	if start+uint64(size) > uint64(a.hi) || start == 0 || a.borrowed {
		return a.reserveSlow(size, mask)
	}
	return uint32(start), true
}

// reserveSlow is Reserve when the buffer must open or grow, or the arena is borrowed.
func (a *Arena) reserveSlow(size uint32, mask uint64) (uint32, bool) {
	a.Lendable()
	if a.lo == 0 {
		start := (Reserved + mask) &^ mask
		return uint32(start), a.open(start + uint64(size))
	}
	start := (uint64(a.lo) + mask) &^ mask
	return uint32(start), a.grow(start + uint64(size) - uint64(a.lo))
}

// open takes the buffer to its capacity, or a new one of at least need bytes, and reserves the
// header.
func (a *Arena) open(need uint64) bool {
	limit := a.limit()
	if need > limit {
		return false
	}
	if c := uint64(cap(a.buf)); need > c {
		a.buf = make([]byte, 0, min(max(need, 2*c), limit))
	}
	a.buf = a.buf[:min(uint64(cap(a.buf)), limit)]
	clear(a.buf[:Reserved])
	a.lo, a.hi = Reserved, uint32(len(a.buf))
	return true
}

// grow makes room for n more bytes between lo and hi, keeping the free bytes. The buffer at least
// doubles, so moving the top to the new end is amortized. Growth is zero-filled.
func (a *Arena) grow(n uint64) bool {
	if a.lo == 0 {
		return a.open(Reserved + n)
	}
	length, top := uint64(len(a.buf)), uint64(a.TopLen())
	need := uint64(a.lo) + top + n
	limit := a.limit()
	if need > limit {
		return false
	}
	if need <= length {
		panic("laze: grow with room left")
	}
	size := min(max(need, 2*length), limit)
	buf := make([]byte, size)
	copy(buf, a.buf[:a.hi])
	copy(buf[size-top:], a.buf[a.hi:])
	a.buf, a.hi = buf, uint32(size-top)
	return true
}

// Free returns the free space, between the values and the top: the working memory of an
// operation that takes the arena as its work arena. Its bytes are stale.
func (a *Arena) Free() []byte { return a.buf[a.lo:a.hi:a.hi] }

// GrowFree grows the free space to at least n bytes, keeping the bytes it holds, and opens an
// arena not yet opened. It reports false, the arena as it was, if values, top and free space would
// pass the limit. Growth may move the buffer, so a slice from Free or Buf before it is stale.
func (a *Arena) GrowFree(n uint64) bool {
	if a.lo == 0 {
		return a.open(Reserved + n)
	}
	return uint64(a.hi-a.lo) >= n || a.grow(n)
}

// FreeMax returns the most bytes the free space may grow to.
func (a *Arena) FreeMax() uint64 {
	used := uint64(max(a.lo, Reserved)) + uint64(a.TopLen())
	return a.limit() - min(a.limit(), used)
}

// Max returns the most bytes values and top may add up to.
func (a *Arena) Max() uint64 { return a.limit() }

// SetMax sets the max of an arena with no top to n, or to its values' end if that is more, and
// gives up the free space past it, so what fits does not depend on the buffer it had.
func (a *Arena) SetMax(n uint64) {
	if a.TopLen() != 0 {
		panic("laze: SetMax with a top")
	}
	a.max = uint32(min(max(n, uint64(a.lo), 1), math.MaxUint32))
	a.buf = a.buf[:min(uint64(len(a.buf)), uint64(a.max))]
	a.hi = uint32(len(a.buf))
}

// Shrink moves the buffer to one that ends the free space at end, between the values and the top,
// so the bytes past it are the garbage collector's.
func (a *Arena) Shrink(end uint32) {
	if end < a.lo || end > a.hi {
		panic("laze: Shrink out of the free space")
	}
	top := a.TopLen()
	buf := make([]byte, end+top)
	copy(buf, a.buf[:end])
	copy(buf[end:], a.buf[a.hi:])
	a.buf, a.hi = buf, end
}

// TopLen returns the bytes on the top.
func (a *Arena) TopLen() uint32 { return uint32(len(a.buf)) - a.hi }

// PushTop pushes n zero bytes on the top and returns their distance from the end, the new
// TopLen(). It reports false if values and top would pass the limit.
func (a *Arena) PushTop(n uint32) (uint32, bool) {
	a.Lendable()
	if n > a.hi-a.lo && !a.grow(uint64(n)) {
		return 0, false
	}
	a.hi -= n
	clear(a.buf[a.hi : a.hi+n])
	return a.TopLen(), true
}

// TruncateTop pops the top down to n bytes.
func (a *Arena) TruncateTop(n uint32) {
	if n > a.TopLen() {
		panic("laze: bad top length")
	}
	a.hi = uint32(len(a.buf)) - n
}

// Mem returns the bytes from offset o. They are the values up to Len, or, for o = -d mod 2^32
// with d at most TopLen, the top from distance d to the end. Values and top offsets can't
// overlap, as Len plus TopLen is at most len(buf) < 2^32. Any other o returns a slice that panics
// on use or slicing. So an unvalidated pointer in [2^32 - TopLen, 2^32) reads the top while it
// holds anything.
func (a *Arena) Mem(o uint32) []byte {
	if o < a.lo {
		return a.buf[o:a.lo]
	}
	t := a.buf[a.hi:]
	return t[uint32(len(t))+o:]
}

// CopyDown allocates n elements of size bytes at align and copies into them, in push order, the n
// staged at distances base+size to base+n*size. With n == 0 it returns align. It reports false,
// copying nothing, if they don't fit. Growth moves the top, so it reads the top after allocating.
func (a *Arena) CopyDown(base, n, size, align uint32) (uint32, bool) {
	if n == 0 {
		return align, true
	}
	p, ok := a.Alloc(n*size, align)
	if !ok {
		return 0, false
	}
	src, dst := a.TopAt(base + n*size)[:n*size], a.buf[p:p+n*size]
	for i := range n {
		copy(dst[i*size:(i+1)*size], src[(n-1-i)*size:])
	}
	return p, true
}

// Gather allocates n elements of size bytes at align and copies into them the staged elements at
// the distances in the n words at distance perm, in word order. With n == 0 it returns align. It
// reports false, copying nothing, if they don't fit. It reads the top after allocating, as
// CopyDown does.
func (a *Arena) Gather(perm, n, size, align uint32) (uint32, bool) {
	if n == 0 {
		return align, true
	}
	p, ok := a.Alloc(n*size, align)
	if !ok {
		return 0, false
	}
	words := a.TopAt(perm)[:4*n]
	for i := range n {
		w := binary.LittleEndian.Uint32(words[4*i:])
		copy(a.buf[p+i*size:p+(i+1)*size], a.TopAt(w))
	}
	return p, true
}

// TopAt returns the top from the item at distance d to the end.
func (a *Arena) TopAt(d uint32) []byte {
	if d > a.TopLen() {
		panic("laze: bad top distance")
	}
	return a.buf[uint32(len(a.buf))-d:]
}
