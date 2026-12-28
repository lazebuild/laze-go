package laze

import (
	"encoding/binary"

	"laze.build/laze/internal/arena"
)

// Copy copies the valid value v into dst, which may be v's arena, and returns the copy. Each
// region is its own allocation, in depth-first order, empty lists and strings get a non-null
// pointer at their alignment, and padding and unused payload bytes are 0, so a copy into an empty
// arena is v's canonical bytes (spec/layout.md). The copy is valid, and its maps sorted, when v
// is. If dst has no room, it fails with ErrTooLarge and leaves dst as it was.
func Copy(dst *Arena, v Value) (Value, error) {
	at, err := copyTo(v.Type, (*arena.Arena)(dst), v.View.Arena.Bytes(), v.View.Offset)
	if err != nil {
		return Value{}, err
	}
	return Value{v.Type, View{dst, at}}, nil
}

// CopyAt copies the valid value v into dst, a zero value of v's type in its arena, which may be
// v's. It copies v's inline bytes to dst, and allocates the regions they point to as Copy
// allocates them. If dst's arena has no room, it fails with ErrTooLarge, and dst is part of a value to
// discard.
func CopyAt(dst View, v Value) error {
	var stack copyStack
	c := copier{dst: (*arena.Arena)(dst.Arena), src: v.View.Arena.Bytes()}
	c.run(append(stack[:0], copyWork{t: v.Type.Deref(), off: v.View.Offset, at: dst.Offset}))
	if c.full {
		return ErrTooLarge
	}
	return nil
}

// copyTo copies the value at off of src into dst and returns its offset there. If dst has no
// room, it fails with ErrTooLarge and leaves dst as it was.
func copyTo(t Type, dst *arena.Arena, src []byte, off uint32) (uint32, error) {
	n := dst.Len()
	var stack copyStack
	c := copier{dst: dst, src: src}
	work, at := c.region(stack[:0], t.Deref(), off)
	c.run(work)
	if c.full {
		dst.Rewind(n)
		return 0, ErrTooLarge
	}
	return at, nil
}

// copyArg copies a, a valid argument of type t in memory, into dst, which is empty, as a value of
// type t at Reserved. It reports false if dst has no room.
func (t Type) copyArg(dst *Arena, a Arg) bool {
	t = t.Deref()
	n := t.node()
	at, ok := dst.in().Alloc(n.size(), n.align())
	if !ok {
		return false
	}
	var stack copyStack
	work := stack[:0]
	c := copier{dst: dst.in()}
	switch a.Kind {
	case ArgList:
		c.src = a.List.arena.Bytes()
		work = c.list(work, t.child(n.elem()), a.List.ptr, a.List.n, at)
	case ArgBox:
		c.src = a.Value.Arena.Bytes()
		work, a.Value.Offset = c.region(work, t.child(n.elem()), a.Value.Offset)
		c.putU32(at, a.Value.Offset)
	default:
		c.src = a.Value.Arena.Bytes()
		work = append(work, copyWork{t: t, off: a.Value.Offset, at: at})
	}
	c.run(work)
	return !c.full
}

// copier allocates each region zeroed and copies only the bytes of the values in it, so padding
// and unused payload bytes are never written.
//
// Its methods take the copies left to do, last first, and return them with those they add. So a value
// can nest deeper than the native stack, and regions stay in depth-first order.
type copier struct {
	dst *arena.Arena
	src []byte
	// full is whether an allocation had no room, which ends the copy.
	full bool
}

// copyWork is a deferred fill(t, off, at), or with elems the fills of n elements from there. t is
// dereferenced.
type copyWork struct {
	t          Type
	off, at, n uint32
	elems      bool
}

// copyStack is room for the copies left to do of most values.
type copyStack [32]copyWork

func (c *copier) run(work []copyWork) {
	for len(work) > 0 && !c.full {
		w := work[len(work)-1]
		work = work[:len(work)-1]
		if !w.elems {
			work = c.fill(work, w.t, w.off, w.at)
			continue
		}
		if w.n > 0 {
			size := w.t.node().size()
			work = append(work, copyWork{w.t, w.off + size, w.at + size, w.n - 1, true})
			work = c.fill(work, w.t, w.off, w.at)
		}
	}
}

// bytes copies n bytes from src at off to a new allocation, and returns its offset, or false if
// dst has no room.
func (c *copier) bytes(off, n, align uint32) (uint32, bool) {
	at, ok := c.dst.Alloc(n, align)
	if ok {
		copy(c.dst.Bytes()[at:at+n], c.src[off:off+n])
	}
	c.full = c.full || !ok
	return at, ok
}

// region allocates a zeroed value behind a pointer, leaving its fill in work, and returns its
// offset, or 0 if dst has no room.
func (c *copier) region(work []copyWork, t Type, off uint32) ([]copyWork, uint32) {
	n := t.node()
	at, ok := c.dst.Alloc(n.size(), n.align())
	if !ok {
		c.full = true
		return work, 0
	}
	return append(work, copyWork{t: t, off: off, at: at}), at
}

// fill writes the value at off to the zeroed bytes at `at`, copying what its pointers refer to and
// leaving their fills in work.
func (c *copier) fill(work []copyWork, t Type, off, at uint32) []copyWork {
	n := t.node()
	switch k := n.kind(); {
	case isText(k):
		c.str(c.u32(off), c.u32(off+4), at)
	case k == kindList && n.length() > 0:
		if elem := t.child(n.elem()); !flat(elem.node().kind()) {
			return append(work, copyWork{elem, off, at, n.length(), true})
		}
		c.move(off, at, n.size())
	case k == kindList || k == kindMap:
		return c.list(work, t.child(n.elem()), c.u32(off), c.u32(off+4), at)
	case k == kindRecord || k == kindTuple:
		for i := n.fieldCount(); i > 0; i-- {
			fo, ft := n.field(i - 1)
			work = append(work, copyWork{t: t.child(ft), off: off + fo, at: at + fo})
		}
	case k == kindBox:
		work, ptr := c.region(work, t.child(n.elem()), c.u32(off))
		c.putU32(at, ptr)
		return work
	case k == kindOption:
		if some := c.src[off]; some != 0 {
			p := n.payloadOffset()
			c.dst.Mem(at)[0] = some
			return append(work, copyWork{t: t.child(n.elem()), off: off + p, at: at + p})
		}
	case k == kindVariant || k == kindResult:
		c.move(off, at, n.discSize())
		var disc [4]byte
		copy(disc[:], c.src[off:off+n.discSize()])
		if ct, ok := n.caseTy(binary.LittleEndian.Uint32(disc[:])); ok {
			p := n.payloadOffset()
			return append(work, copyWork{t: t.child(ct), off: off + p, at: at + p})
		}
	default:
		c.move(off, at, n.size())
	}
	return work
}

// str copies the n bytes of a string at ptr, and writes their new offset and length at `at`, or
// nothing if dst has no room.
func (c *copier) str(ptr, n, at uint32) {
	moved, ok := uint32(1), true
	if n > 0 {
		moved, ok = c.bytes(ptr, n, 1)
	}
	if ok {
		c.putPair(at, moved, n)
	}
}

// list copies the count elements or entries at ptr of type elem, leaving their fills in work, and
// writes their new offset and count at `at`, or nothing if dst has no room. Elements without pointers
// or padding are copied whole.
func (c *copier) list(work []copyWork, elem Type, ptr, count, at uint32) []copyWork {
	e := elem.node()
	moved, ok := e.align(), true
	switch {
	case count == 0:
	case flat(e.kind()):
		moved, ok = c.bytes(ptr, count*e.size(), e.align())
	default:
		moved, ok = c.dst.Alloc(count*e.size(), e.align())
		work = append(work, copyWork{elem, ptr, moved, count, true})
	}
	if ok {
		c.putPair(at, moved, count)
	}
	c.full = !ok
	return work
}

// move copies n bytes from src at off to dst at `at`.
func (c *copier) move(off, at, n uint32) {
	d, s := c.dst.Mem(at)[:n], c.src[off:off+n]
	switch n {
	case 1:
		d[0] = s[0]
	case 4:
		binary.LittleEndian.PutUint32(d, binary.LittleEndian.Uint32(s))
	case 8:
		binary.LittleEndian.PutUint64(d, binary.LittleEndian.Uint64(s))
	default:
		copy(d, s)
	}
}

// flat reports whether a value of kind k is its own bytes, with no pointers and no padding.
func flat(k uint8) bool { return k < kindString }

func (c *copier) u32(off uint32) uint32 { return binary.LittleEndian.Uint32(c.src[off:]) }

func (c *copier) putU32(off, v uint32) { binary.LittleEndian.PutUint32(c.dst.Mem(off), v) }

// putPair writes a pointer and a length at off.
func (c *copier) putPair(off, ptr, n uint32) {
	d := c.dst.Mem(off)[:8]
	binary.LittleEndian.PutUint32(d, ptr)
	binary.LittleEndian.PutUint32(d[4:], n)
}
