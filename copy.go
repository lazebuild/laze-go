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
	c := copier{dst: (*arena.Arena)(dst.Arena), src: v.View.Arena.Bytes()}
	c.value(v.Type.Deref(), v.View.Offset, dst.Offset)
	if c.full {
		return ErrTooLarge
	}
	return nil
}

// copyTo copies the value at off of src into dst and returns its offset there. If dst has no
// room, it fails with ErrTooLarge and leaves dst as it was.
func copyTo(t Type, dst *arena.Arena, src []byte, off uint32) (uint32, error) {
	n := dst.Len()
	c := copier{dst: dst, src: src}
	t = t.Deref()
	at := c.region(t)
	if c.value(t, off, at); c.full {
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
	c := copier{dst: dst.in()}
	switch a.Kind {
	case ArgList:
		c.src = a.List.arena.Bytes()
		c.run(c.list(t.child(n.elem()), a.List.ptr, a.List.n, at))
	case ArgBox:
		c.src = a.Value.Arena.Bytes()
		elem := t.child(n.elem())
		to := c.region(elem)
		c.putU32(at, to)
		c.value(elem, a.Value.Offset, to)
	default:
		c.src = a.Value.Arena.Bytes()
		c.value(t, a.Value.Offset, at)
	}
	return !c.full
}

// copier allocates each region zeroed and copies only the bytes of the values in it, so padding
// and unused payload bytes are never written.
//
// It keeps the lists and records it is in on a stack as deep as a value nests, and not on the native one.
type copier struct {
	dst *arena.Arena
	src []byte
	// full is whether an allocation had no room, which ends the copy.
	full bool
}

// parts are the parts left of a value to copy from off to at, zeroed bytes: parts i to n - 1, which are
// the elements of a list or the entries of a map, each of type t, or with fields those of a record or tuple
// of type t. t is dereferenced.
type parts struct {
	t       Type
	off, at uint32
	i, n    uint32
	fields  bool
}

// value copies the value at off of type t, dereferenced, to the zeroed bytes at at, and what it points to
// to regions of their own, in depth-first order.
func (c *copier) value(t Type, off, at uint32) {
	if !c.full {
		c.run(c.fill(t, off, at))
	}
}

// run copies the parts of w, and of each value they open.
func (c *copier) run(w parts) {
	if w.n == 0 {
		return
	}
	// The values that w is in, each of which has parts left and is a level deeper than the one before.
	var stack [maxDepth]parts
	depth := 0
	for !c.full {
		t, off, at := w.t, w.off, w.at
		if n := t.node(); w.fields {
			fo, ft := n.field(w.i)
			t, off, at = t.child(ft), off+fo, at+fo
		} else {
			w.off, w.at = off+n.size(), at+n.size()
		}
		w.i++
		open := c.fill(t, off, at)
		// A value closes before its last part opens, so a chain of last parts keeps nothing.
		switch done := w.i == w.n; {
		case open.n > 0:
			if !done {
				stack[depth] = w
				depth++
			}
			w = open
		case done:
			if depth == 0 {
				return
			}
			depth--
			w = stack[depth]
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

// region allocates a zeroed value of type t, and returns its offset, or 0 if dst has no room.
func (c *copier) region(t Type) uint32 {
	n := t.node()
	at, ok := c.dst.Alloc(n.size(), n.align())
	c.full = c.full || !ok
	return at
}

// fill copies the value at off to the zeroed bytes at at, following boxes, options and payloads up to a
// value with parts, and returns those, or none.
func (c *copier) fill(t Type, off, at uint32) parts {
	for {
		n := t.node()
		switch k := n.kind(); {
		case isText(k):
			c.str(c.u32(off), c.u32(off+4), at)
			return parts{}
		case k == kindList && n.length() > 0:
			if elem := t.child(n.elem()); !flat(elem.node().kind()) {
				return parts{t: elem, off: off, at: at, n: n.length()}
			}
			c.move(off, at, n.size())
			return parts{}
		case k == kindList || k == kindMap:
			return c.list(t.child(n.elem()), c.u32(off), c.u32(off+4), at)
		case k == kindRecord || k == kindTuple:
			return parts{t: t, off: off, at: at, n: n.fieldCount(), fields: true}
		case k == kindBox:
			t, off = t.child(n.elem()), c.u32(off)
			to := c.region(t)
			if c.full {
				return parts{}
			}
			c.putU32(at, to)
			at = to
		case k == kindOption:
			some := c.src[off]
			if some == 0 {
				return parts{}
			}
			c.dst.Mem(at)[0] = some
			p := n.payloadOffset()
			t, off, at = t.child(n.elem()), off+p, at+p
		case k == kindVariant || k == kindResult:
			c.move(off, at, n.discSize())
			var disc [4]byte
			copy(disc[:], c.src[off:off+n.discSize()])
			ct, ok := n.caseTy(binary.LittleEndian.Uint32(disc[:]))
			if !ok {
				return parts{}
			}
			p := n.payloadOffset()
			t, off, at = t.child(ct), off+p, at+p
		default:
			c.move(off, at, n.size())
			return parts{}
		}
	}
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

// list allocates the count elements or entries at ptr of type elem, writes their new offset and count at
// at, and returns them to copy. Elements without pointers or padding are copied here. It writes nothing if
// dst has no room.
func (c *copier) list(elem Type, ptr, count, at uint32) parts {
	e := elem.node()
	moved, ok := e.align(), true
	var left parts
	switch {
	case count == 0:
	case flat(e.kind()):
		moved, ok = c.bytes(ptr, count*e.size(), e.align())
	default:
		moved, ok = c.dst.Alloc(count*e.size(), e.align())
		left = parts{t: elem, off: ptr, at: moved, n: count}
	}
	if c.full = !ok; c.full {
		return parts{}
	}
	c.putPair(at, moved, count)
	return left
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
