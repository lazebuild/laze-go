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

// CopyAt copies the valid value v into dst, a zeroed slot of v's type in its arena, which may be
// v's. It copies v's inline bytes to dst, and allocates the regions they point to as Copy
// allocates them. If dst's arena has no room, it fails with ErrTooLarge and leaves what it
// allocated unused.
func CopyAt(dst View, v Value) error {
	c := copier{dst: (*arena.Arena)(dst.Arena), src: v.View.Arena.Bytes()}
	c.work = append(c.work, copyWork{t: v.Type.Deref(), off: v.View.Offset, at: dst.Offset})
	c.run()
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
	at := c.region(t.Deref(), off)
	c.run()
	if c.full {
		dst.Rewind(n)
		return 0, ErrTooLarge
	}
	return at, nil
}

// moveTo moves mem, a valid contained value of type t, to the zero value at off of dst, and adds what
// it points to to dst. It copies the bytes whole, and adds the distance they moved to each pointer. It
// fails with ErrTooLarge if dst has no room.
func moveTo(t Type, mem []byte, dst *arena.Arena, off uint32) error {
	t = t.Deref()
	// What the value points to is past it, and keeps its place from a multiple of 8.
	end := Reserved + t.node().size()
	pad := end % 8
	at, ok := dst.Alloc(pad+uint32(len(mem))-end, 8)
	if !ok {
		return ErrTooLarge
	}
	b := dst.Bytes()
	copy(b[at+pad:], mem[end:])
	copy(b[off:], mem[Reserved:end])
	var work [32]copyWork
	r := relocator{mem: b, delta: at + pad - end, work: append(work[:0], copyWork{t: t, off: off, n: 1})}
	r.run()
	return nil
}

// relocator adds delta to each pointer of a value in mem, once the values pointed to have moved as far.
type relocator struct {
	mem   []byte
	delta uint32
	// work holds the values left to do, as copier's does, with their offsets in mem.
	work []copyWork
}

// run moves the pointers of the values in work.
func (r *relocator) run() {
	for len(r.work) > 0 {
		w := &r.work[len(r.work)-1]
		t, off := w.t, w.off
		if w.n--; w.n == 0 {
			r.work = r.work[:len(r.work)-1]
		} else {
			w.off += t.node().size()
		}
		r.value(t, off)
	}
}

// value moves the pointers in the inline part, at off, of a value of type t, and leaves the values
// inside it and behind them in work.
func (r *relocator) value(t Type, off uint32) {
	n := t.node()
	switch k := n.kind(); {
	case isText(k):
		r.pointer(off, binary.LittleEndian.Uint32(r.mem[off+4:]))
	case k == kindList && n.length() > 0:
		r.values(t.child(n.elem()), off, n.length())
	case k == kindList || k == kindMap:
		count := binary.LittleEndian.Uint32(r.mem[off+4:])
		r.values(t.child(n.elem()), r.pointer(off, count), count)
	case k == kindBox:
		r.values(t.child(n.elem()), r.pointer(off, 1), 1)
	case k == kindRecord || k == kindTuple:
		for i := range n.fieldCount() {
			at, ft := n.field(i)
			r.values(t.child(ft), off+at, 1)
		}
	case k == kindOption:
		if r.mem[off] != 0 {
			r.values(t.child(n.elem()), off+n.payloadOffset(), 1)
		}
	case k == kindVariant || k == kindResult:
		var disc [4]byte
		copy(disc[:], r.mem[off:off+n.discSize()])
		if ct, ok := n.caseTy(binary.LittleEndian.Uint32(disc[:])); ok {
			r.values(t.child(ct), off+n.payloadOffset(), 1)
		}
	}
}

// pointer moves the pointer at off to count values, and returns it. A pointer to none points at no
// region, and stays.
func (r *relocator) pointer(off, count uint32) uint32 {
	ptr := binary.LittleEndian.Uint32(r.mem[off:])
	if count > 0 {
		ptr += r.delta
		binary.LittleEndian.PutUint32(r.mem[off:], ptr)
	}
	return ptr
}

// values leaves count values of type t from off in work, if they can hold a pointer.
func (r *relocator) values(t Type, off, count uint32) {
	if count > 0 && !flat(t.node().kind()) {
		r.work = append(r.work, copyWork{t: t, off: off, n: count})
	}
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
		ptr, count := c.list(t.child(n.elem()), a.List.ptr, a.List.n)
		c.putPair(at, ptr, count)
	case ArgBox:
		c.src = a.Value.Arena.Bytes()
		c.putU32(at, c.region(t.child(n.elem()), a.Value.Offset))
	default:
		c.src = a.Value.Arena.Bytes()
		c.work = append(c.work, copyWork{t: t, off: a.Value.Offset, at: at})
	}
	c.run()
	return !c.full
}

// copier allocates each region zeroed and copies only the bytes of the values in it, so padding
// and unused payload bytes are never written.
type copier struct {
	dst *arena.Arena
	src []byte
	// work holds the copies left to do, last first, so a value can nest deeper than the native
	// stack. Each is done before the ones below it, so regions stay in depth-first order.
	work []copyWork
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

func (c *copier) run() {
	for len(c.work) > 0 && !c.full {
		w := c.work[len(c.work)-1]
		c.work = c.work[:len(c.work)-1]
		if !w.elems {
			c.fill(w.t, w.off, w.at)
			continue
		}
		if w.n > 0 {
			size := w.t.node().size()
			c.work = append(c.work, copyWork{w.t, w.off + size, w.at + size, w.n - 1, true})
			c.fill(w.t, w.off, w.at)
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
func (c *copier) region(t Type, off uint32) uint32 {
	n := t.node()
	at, ok := c.dst.Alloc(n.size(), n.align())
	if !ok {
		c.full = true
		return 0
	}
	c.work = append(c.work, copyWork{t: t, off: off, at: at})
	return at
}

// fill writes the value at off to the zeroed bytes at `at`, copying what its pointers refer to and
// leaving their fills in work.
func (c *copier) fill(t Type, off, at uint32) {
	n := t.node()
	switch k := n.kind(); {
	case isText(k):
		ptr, size := c.str(off)
		c.putPair(at, ptr, size)
	case k == kindList || k == kindMap:
		if k == kindList && n.length() > 0 {
			elem := t.child(n.elem())
			if flat(elem.node().kind()) {
				c.move(off, at, n.size())
				return
			}
			c.work = append(c.work, copyWork{elem, off, at, n.length(), true})
			return
		}
		ptr, count := c.list(t.child(n.elem()), c.u32(off), c.u32(off+4))
		c.putPair(at, ptr, count)
	case k == kindRecord || k == kindTuple:
		for i := n.fieldCount(); i > 0; i-- {
			fo, ft := n.field(i - 1)
			c.work = append(c.work, copyWork{t: t.child(ft), off: off + fo, at: at + fo})
		}
	case k == kindBox:
		c.putU32(at, c.region(t.child(n.elem()), c.u32(off)))
	case k == kindOption:
		if some := c.src[off]; some != 0 {
			p := n.payloadOffset()
			c.dst.Bytes()[at] = some
			c.work = append(c.work, copyWork{t: t.child(n.elem()), off: off + p, at: at + p})
		}
	case k == kindVariant || k == kindResult:
		c.cased(t, n, off, at)
	default:
		c.move(off, at, n.size())
	}
}

// cased is fill of a variant or result, whose node is n.
func (c *copier) cased(t Type, n node, off, at uint32) {
	var disc uint32
	switch d := c.dst.Bytes()[at:]; n.discSize() {
	case 1:
		disc = uint32(c.src[off])
		d[0] = byte(disc)
	case 2:
		disc = uint32(binary.LittleEndian.Uint16(c.src[off:]))
		binary.LittleEndian.PutUint16(d, uint16(disc))
	default:
		disc = c.u32(off)
		binary.LittleEndian.PutUint32(d, disc)
	}
	if ct, ok := n.caseTy(disc); ok {
		p := n.payloadOffset()
		c.work = append(c.work, copyWork{t: t.child(ct), off: off + p, at: at + p})
	}
}

// str copies the bytes of the string at off, and returns their new offset and length, or an empty
// string if dst has no room.
func (c *copier) str(off uint32) (uint32, uint32) {
	ptr, n := c.u32(off), c.u32(off+4)
	if n == 0 {
		return 1, 0
	}
	if at, ok := c.bytes(ptr, n, 1); ok {
		return at, n
	}
	return 1, 0
}

// list copies the count elements or entries at ptr of type elem, leaving their fills in work, and
// returns their new offset and count, or an empty list if dst has no room. Elements without
// pointers or padding are copied whole.
func (c *copier) list(elem Type, ptr, count uint32) (uint32, uint32) {
	e := elem.node()
	moved, ok := uint32(0), false
	switch {
	case count == 0:
	case flat(e.kind()):
		moved, ok = c.bytes(ptr, count*e.size(), e.align())
	default:
		if moved, ok = c.dst.Alloc(count*e.size(), e.align()); ok {
			c.work = append(c.work, copyWork{elem, ptr, moved, count, true})
		}
		c.full = c.full || !ok
	}
	if !ok {
		return e.align(), 0
	}
	return moved, count
}

// move copies n bytes from src at off to dst at `at`.
func (c *copier) move(off, at, n uint32) {
	d, s := c.dst.Bytes()[at:at+n], c.src[off:off+n]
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

func (c *copier) putU32(off, v uint32) { binary.LittleEndian.PutUint32(c.dst.Bytes()[off:], v) }

// putPair writes a pointer and a length at off.
func (c *copier) putPair(off, ptr, n uint32) {
	d := c.dst.Bytes()[off : off+8]
	binary.LittleEndian.PutUint32(d, ptr)
	binary.LittleEndian.PutUint32(d[4:], n)
}
