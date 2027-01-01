package laze

import (
	"encoding/binary"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
)

// CopyAt copies the valid value v into dst, a new value of the same type, such as shop.NewOrder or the Init of an
// option returns, or an element of a new list. Of a box, it copies the value in v to that in dst, a box that
// shop.NewCover returns. The arena of dst may be v's. It copies v's inline bytes to dst, whose
// bytes are still zero, and allocates each region that they point to, in depth-first order. Empty
// lists and strings get a non-null pointer at their alignment, and padding and unused payload bytes are 0.
// So a copy into an empty arena is v's canonical bytes (laze spec/layout.md). The copy is valid, and its
// maps sorted, when v is.
//
// It pays a step for each 8 bytes copied. If dst's arena has no room or too few steps, it fails with ErrTooLarge or
// ErrCostLimit and adds nothing there, and dst is part of a value to discard.
func CopyAt[T interface {
	~struct{ VIEW View }
	Typed
}](dst, v T) error {
	x := v.VALUE()
	if x.Type.Kind() == "box" {
		// The view of a box is that of the value in it.
		x = x.Type.Elem().At(x.Arg.View())
	}
	return x.Type.CopyAt(dst.VALUE().Arg.View(), x.Arg)
}

// CopyAt copies x, a valid value of type t, into dst, the place of a new one, as the func CopyAt does.
func (t Type) CopyAt(dst View, x Arg) error {
	t = t.Deref()
	n := t.node()
	c := newCopier(dst.Arena, x)
	c.size = uint64(n.Size())
	switch pass := t.Pass(); {
	case pass == PassPlace && n.Kind() != offsets.KindBox:
		c.value(t, uint32(x.Bits), dst.Offset)
		return c.end()
	case pass != PassBits:
		x.Bits = c.root(t, x.List())
	}
	if err := c.end(); err != nil {
		return err
	}
	// What is left is a scalar, or the pointer of a box, or that and the length of a range.
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], x.Bits)
	copy(dst.bytes(0), b[:n.Size()])
	return nil
}

// Copy adds a copy of x, a valid value of type t in memory, to a's values, as CopyAt copies one, and returns
// it. It fails with ErrTooLarge or ErrCostLimit, and adds nothing, if a has no room or too few steps.
func (t Type) Copy(a *Arena, x Arg) (Arg, error) {
	c := newCopier(a, x)
	bits := c.root(t.Deref(), x.List())
	if err := c.end(); err != nil {
		return Arg{}, err
	}
	return Arg{Arena: a, Bits: bits}, nil
}

// copier allocates each region zeroed and copies only the bytes of the values in it, so padding
// and unused payload bytes are never written.
//
// It keeps the lists and records it is in on a stack as deep as a value nests, and not on the native one.
type copier struct {
	dst   *arena.Arena
	src   []byte
	start uint32 // the end of dst's values before the copy
	size  uint64 // the bytes copied
	// full is whether an allocation had no room, which ends the copy.
	full bool
}

func newCopier(dst *Arena, x Arg) copier {
	c := copier{dst: dst.in()}
	c.start = c.dst.Len()
	if x.Arena != nil {
		c.src = x.Arena.in().Buf()
	}
	return c
}

// root copies the value of type t, dereferenced, that l is the place or the handle of, and returns the bits of the copy.
func (c *copier) root(t Type, l List) uint64 {
	n := t.node()
	var at uint32
	switch {
	case isText(n.Kind()):
		at = c.str(l.ptr, l.n)
	case t.Pass() == PassRange:
		var items parts
		at, items = c.list(t.child(n.Elem()), l.ptr, l.n)
		c.run(items)
	default:
		if n.Kind() == offsets.KindBox {
			t = t.child(n.Elem())
		}
		at = c.region(t)
		c.value(t, l.ptr, at)
	}
	return uint64(at) | uint64(l.n)<<32
}

// end pays for the copy, and returns its error. A copy that fails leaves nothing in dst's values.
func (c *copier) end() error {
	var err error
	switch {
	case !c.dst.PayBytes(c.size):
		err = ErrCostLimit
	case c.full:
		err = ErrTooLarge
	default:
		return nil
	}
	c.dst.SetLen(c.start)
	return err
}

// alloc allocates size zeroed bytes at align, and returns their offset, or 0 if dst has no room.
func (c *copier) alloc(size, align uint32) uint32 {
	at, ok := c.dst.Alloc(size, align)
	if !ok {
		c.full = true
		return 0
	}
	c.size += uint64(size)
	return at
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
			fo, ft := t.Linked.nodes.Field(t.Index, w.i)
			t, off, at = t.child(ft), off+fo, at+fo
		} else {
			w.off, w.at = off+n.Size(), at+n.Size()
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

// bytes copies n bytes from src at off to a new allocation, and returns its offset.
func (c *copier) bytes(off, n, align uint32) uint32 {
	at := c.alloc(n, align)
	if !c.full {
		copy(c.dst.Mem(at), c.src[off:off+n])
	}
	return at
}

// region allocates a zeroed value of type t, and returns its offset.
func (c *copier) region(t Type) uint32 {
	n := t.node()
	return c.alloc(n.Size(), n.Align())
}

// fill copies the value at off to the zeroed bytes at at, following boxes, options and payloads up to a
// value with parts, and returns those, or none.
func (c *copier) fill(t Type, off, at uint32) parts {
	for {
		n := t.node()
		switch k := n.Kind(); {
		case isText(k):
			c.putPair(at, c.str(c.u32(off), c.u32(off+4)), c.u32(off+4))
			return parts{}
		case k == offsets.KindList && n.Len() > 0:
			if elem := t.child(n.Elem()); !flat(elem.node().Kind()) {
				return parts{t: elem, off: off, at: at, n: n.Len()}
			}
			c.move(off, at, n.Size())
			return parts{}
		case k == offsets.KindList || k == offsets.KindMap:
			moved, items := c.list(t.child(n.Elem()), c.u32(off), c.u32(off+4))
			c.putPair(at, moved, c.u32(off+4))
			return items
		case k == offsets.KindRecord || k == offsets.KindTuple:
			return parts{t: t, off: off, at: at, n: n.FieldCount(), fields: true}
		case k == offsets.KindBox:
			t, off = t.child(n.Elem()), c.u32(off)
			to := c.region(t)
			c.putU32(at, to)
			if at = to; c.full {
				return parts{}
			}
		case k == offsets.KindOption:
			some := c.src[off]
			if some == 0 {
				return parts{}
			}
			c.dst.Mem(at)[0] = some
			p := n.Payload()
			t, off, at = t.child(n.Elem()), off+p, at+p
		case k == offsets.KindVariant || k == offsets.KindResult:
			c.move(off, at, n.DiscSize())
			var disc [4]byte
			copy(disc[:], c.src[off:off+n.DiscSize()])
			ct, ok := t.Linked.nodes.Case(t.Index, le32(disc[:]))
			if !ok {
				return parts{}
			}
			p := n.Payload()
			t, off, at = t.child(ct), off+p, at+p
		default:
			c.move(off, at, n.Size())
			return parts{}
		}
	}
}

// str copies the n bytes of a string at ptr, and returns their new offset.
func (c *copier) str(ptr, n uint32) uint32 {
	if n == 0 {
		return 1
	}
	return c.bytes(ptr, n, 1)
}

// list allocates the count elements or entries at ptr of type elem, and returns their new offset, and them
// to copy. Elements without pointers or padding are copied here.
func (c *copier) list(elem Type, ptr, count uint32) (uint32, parts) {
	e := elem.node()
	switch {
	case count == 0:
		return e.Align(), parts{}
	case flat(e.Kind()):
		return c.bytes(ptr, count*e.Size(), e.Align()), parts{}
	}
	moved := c.alloc(count*e.Size(), e.Align())
	return moved, parts{t: elem, off: ptr, at: moved, n: count}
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
func flat(k offsets.Kind) bool { return k < offsets.KindString }

func (c *copier) u32(off uint32) uint32 { return binary.LittleEndian.Uint32(c.src[off:]) }

func (c *copier) putU32(off, v uint32) { binary.LittleEndian.PutUint32(c.dst.Mem(off), v) }

// putPair writes a pointer and a length at off.
func (c *copier) putPair(off, ptr, n uint32) {
	d := c.dst.Mem(off)[:8]
	binary.LittleEndian.PutUint32(d, ptr)
	binary.LittleEndian.PutUint32(d[4:], n)
}
