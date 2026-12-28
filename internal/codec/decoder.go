package codec

import (
	"bytes"
	"encoding/binary"
	"math"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	meta "laze.build/laze/internal/schema"
)

// Op is what an open frame decodes.
type Op uint8

const (
	OpList    Op = iota
	OpTuple      // a tuple, a fixed-length list, or a record that is an array
	OpRecord     // a record that is an object
	OpTagged     // a tagged variant's payload record, whose tag member is not one of its fields
	OpCased      // a variant that is an object of its case
	OpIndexed    // a variant that is an array of its case's index and the payload
	OpMap
	OpEntries
	OpFlags
)

// Space is where a slot is: the arena's values, or its top, where Off is a distance from the
// buffer's end, which survives growth.
type Space uint8

const (
	SpaceArena Space = iota
	SpaceTop
)

// Slot is where a value's inline part is written.
type Slot struct {
	Space Space
	Off   uint32
}

// Plus returns the slot n bytes on, which is further from the end on the top.
func (s Slot) Plus(n uint32) Slot {
	if s.Space == SpaceTop {
		return Slot{SpaceTop, s.Off - n}
	}
	return Slot{SpaceArena, s.Off + n}
}

// Frame is an open container being decoded.
type Frame struct {
	Op      Op
	Space   Space
	Floor   uint8  // the models' slots in use when it opened
	Endless bool   // whether a break ends it, for a format that has them
	Level   uint16 // the container's level (laze spec/layout.md Validation)
	Ty      uint32 // the container's node; Record, Tagged: the record's, or None for a case without payload
	Off     uint32
	At      uint32 // position of the container
	Base    uint32 // the top's length when it opened; Record, Tagged: after its seen bitset, the item at Base
	Count   uint32 // items or members read
	Left    uint32 // items or members left, for a format that counts them ahead
	Next    uint32 // Record: predicted field. List, Map, fixed list: element size
	Aux     uint32 // List, Map, fixed list: element type. Tagged: the variant. Cased: the case
	dup     uint32 // Record, Tagged: position of the first repeated member's value, or 0
}

// Slot returns where the container's value is written.
func (f *Frame) Slot() Slot { return Slot{f.Space, f.Off} }

func (f *Frame) bitsetLen(fields uint32) uint32 {
	if f.Op == OpTagged {
		fields++
	}
	return (fields + 7) / 8
}

// Text is a key or short string: a range of the window, or a top item when it isn't in one piece there.
type Text struct {
	Top   bool
	Start uint32 // a position, or the top item's distance
	N     uint32
	Pop   uint32 // the top's length before the item was pushed
}

// Decoder is the state of one decode that no format is part of. It holds no staging, which is on the
// arena's top. Its frames are fixed and reused unzeroed, as the encoder's are.
type Decoder struct {
	Input
	T      Models
	A      *arena.Arena
	Fr     Frame
	frames [MaxDepth]Frame // the open frame's parents
	Depth  uint32          // the open frames
	Level  uint32          // the level of the value holding the one being decoded
	lo     uint32          // the arena's length and top on entry
	top    uint32
}

// Start readies d to decode in as a value of t into a. It allocates the value's inline part, and
// returns its type and slot. Staging uses the arena's top above what is there.
func (d *Decoder) Start(t laze.Type, in []byte, a *laze.Arena) (uint32, Slot, Fault) {
	d.A = (*arena.Arena)(a)
	d.lo, d.top = d.A.Len(), d.A.TopLen()
	if uint64(len(in)) > maxBytes {
		return 0, Slot{}, Fault{TooLarge, 0}
	}
	d.In, d.Base, d.Pos, d.Look, d.Key = in, 0, 0, None, None
	d.Fr, d.Depth, d.Level = Frame{}, 0, 0
	d.T.Reset(t.Linked)
	ty := d.T.Chase(t.Index)
	n := d.T.At(ty)
	off, ok := d.A.Alloc(n.Size(), n.Align())
	if !ok {
		return 0, Slot{}, Fault{TooLarge, 0}
	}
	return ty, Slot{SpaceArena, off}, Fault{}
}

// End ends the decode that f is the fault of. It returns the fault of reading instead, if that failed,
// restores the arena's top, and on failure its values.
func (d *Decoder) End(f Fault) Fault {
	if !d.failed.Ok() {
		f = d.failed
	}
	if f.Ok() && d.A.TopLen() != d.top {
		panic("laze: top not as on entry")
	}
	d.A.TruncateTop(d.top)
	if !f.Ok() {
		d.A.Rewind(d.lo)
	}
	d.In, d.A = nil, nil
	return f
}

// Node returns node t.
func (d *Decoder) Node(t uint32) Node { return d.T.At(t) }

// Push pushes n zero bytes on the top for the value at at, returning their distance.
func (d *Decoder) Push(n, at uint32) (uint32, Fault) {
	w, ok := d.A.PushTop(n)
	if !ok {
		return 0, Fault{TooLarge, at}
	}
	return w, Fault{}
}

// Mem returns the bytes from s to the end of its region.
func (d *Decoder) Mem(s Slot) []byte {
	if s.Space == SpaceTop {
		return d.A.TopAt(s.Off)
	}
	return d.A.Buf()[s.Off:d.A.Len()]
}

// Put writes the low n bytes of x at s.
func (d *Decoder) Put(s Slot, x uint64, n uint32) {
	b := d.Mem(s)
	switch n {
	case 1:
		b[0] = byte(x)
	case 2:
		binary.LittleEndian.PutUint16(b, uint16(x))
	case 4:
		binary.LittleEndian.PutUint32(b, uint32(x))
	case 8:
		binary.LittleEndian.PutUint64(b, x)
	default:
		panic("laze: bad store size")
	}
}

// TestAndSet sets bit i of the bytes at s, returning whether it was set.
func (d *Decoder) TestAndSet(s Slot, i uint32) bool {
	b := &d.Mem(s)[i/8]
	m := byte(1) << (i % 8)
	was := *b&m != 0
	*b |= m
	return was
}

// see marks member i of the open record as read, the member whose value is at pos, and notes the first
// that repeats one for the close to report.
func (d *Decoder) see(i uint32) {
	if d.TestAndSet(Slot{SpaceTop, d.Fr.Base}, i) && d.Fr.dup == 0 {
		d.Fr.dup = d.Pos
	}
}

// Unbox follows the boxes from n at s, allocating each payload cell, zeroed, for the value at at.
func (d *Decoder) Unbox(n Node, s Slot, at uint32) (Node, Slot, Fault) {
	for range maxChain {
		if n.Kind() != meta.KindBox {
			return n, s, Fault{}
		}
		n = d.T.Elem(n)
		cell, ok := d.A.Alloc(n.Size(), n.Align())
		if !ok {
			return n, s, Fault{TooLarge, at}
		}
		d.Put(s, uint64(cell), 4)
		s = Slot{SpaceArena, cell}
	}
	panic("laze: a cycle of boxes")
}

// Bytes returns the bytes of t.
func (d *Decoder) Bytes(t Text) []byte {
	if t.Top {
		return d.A.TopAt(t.Start)[:t.N]
	}
	return d.From(t.Start)[:t.N]
}

// Drop ends the use of t, and pops it if it is on the top.
func (d *Decoder) Drop(t Text) {
	d.Key = None
	if t.Top {
		d.A.TruncateTop(t.Pop)
	}
}

// Pair returns the inline bits of a string, list or map of n elements at p. An empty one points to its
// element's alignment.
func Pair(p, n, align uint32) uint64 {
	if n == 0 {
		return uint64(align)
	}
	return uint64(p) | uint64(n)<<32
}

// ArenaStr writes t, for the value at at, to the arena, returning a string's inline bits.
func (d *Decoder) ArenaStr(t Text, at uint32) (uint64, Fault) {
	if t.N == 0 {
		return Pair(0, 0, 1), Fault{}
	}
	p, ok := d.A.Alloc(t.N, 1)
	if !ok {
		return 0, Fault{TooLarge, at}
	}
	copy(d.A.Buf()[p:p+t.N], d.Bytes(t))
	return Pair(p, t.N, 1), Fault{}
}

// PutBytes writes the bytes from p to the end of the arena's values as the list n of u8 at s, for the
// value at at. Those of a list with a length move to its slot.
func (d *Decoder) PutBytes(n Node, s Slot, p, at uint32) Fault {
	b := d.A.Bytes()[p:]
	size := uint32(len(b))
	if n.Len() == 0 {
		d.Put(s, Pair(p, size, 1), 8)
		return Fault{}
	}
	if size != n.Len() {
		return Fault{WrongLength, at}
	}
	copy(d.Mem(s)[:size], b)
	d.A.SetLen(p)
	return Fault{}
}

// Follow follows n at s through boxes, options and untagged variants, as a value of class c at at
// decodes them, allocating the boxes and writing the discriminants. It returns the node and slot that
// the value decodes into. The node's Ty is None if the value is null and a none or a case without
// payload took it.
// An untagged variant with no case for the value is WrongType.
//
// It fails with DepthLimit first where a payload has a height that takes it past level MaxDepth. These
// types read no item, so following them is bounded by node counts instead. Imports form no cycle, so a
// chain longer than its schema's node count has met a node again and reads nothing.
func (d *Decoder) Follow(n Node, s Slot, c Class, at uint32) (Node, Slot, Fault) {
	l, left := n.s, n.s.count()
	for range maxChain {
		if n.s != l {
			l, left = n.s, n.s.count()
		}
		if left == 0 {
			break
		}
		left--
		if d.Level+n.Height() > MaxDepth {
			return n, s, Fault{DepthLimit, at}
		}
		switch n.Kind() {
		case meta.KindBox:
			var f Fault
			if n, s, f = d.Unbox(n, s, at); !f.Ok() {
				return n, s, f
			}
		case meta.KindOption:
			if c == ClassNull {
				return Node{Ty: None}, s, Fault{}
			}
			d.Put(s, 1, 1)
			s, n = s.Plus(n.PayloadOffset()), d.T.Elem(n)
		case meta.KindVariant:
			if !n.Untagged() {
				return n, s, Fault{}
			}
			i := d.T.ClassCase(n, c)
			if i == None {
				return n, s, Fault{WrongType, at}
			}
			d.Put(s, uint64(i), n.DiscSize())
			d.Level++
			s, n = s.Plus(n.PayloadOffset()), d.T.Case(n, i)
			if n.Ty == None {
				return n, s, Fault{}
			}
		default:
			return n, s, Fault{}
		}
	}
	return n, s, Fault{WrongType, at}
}

// Follows reports whether a value of n is that of a type that Follow leads to.
func (n Node) Follows() bool {
	k := n.Kind()
	return k == meta.KindBox || k == meta.KindOption || k == meta.KindVariant && n.Untagged()
}

// OpenFrame makes the container at at, of type ty in s, the frame, a level deeper, keeping its
// parent's.
func (d *Decoder) OpenFrame(op Op, ty uint32, s Slot, aux, next, at uint32) {
	if d.Depth > 0 {
		d.frames[d.Depth-1] = d.Fr
	}
	d.Fr = Frame{Op: op, Space: s.Space, Floor: uint8(d.T.n), Level: uint16(d.Level + 1), Ty: ty, Off: s.Off, At: at, Base: d.A.TopLen(), Next: next, Aux: aux}
	d.Depth++
}

// OpenRecord opens the record n in s, at at, whose fields are the members of an object.
func (d *Decoder) OpenRecord(n Node, s Slot, at uint32) Fault {
	d.OpenFrame(OpRecord, n.Ty, s, None, 0, at)
	var f Fault
	d.Fr.Base, f = d.Push(d.Fr.bitsetLen(n.FieldCount()), at)
	return f
}

// CloseFrame closes the frame, popping the top to base, its length when the frame opened, and
// reloading the parent's frame.
func (d *Decoder) CloseFrame(base uint32) {
	d.A.TruncateTop(base)
	d.Depth--
	if d.Depth > 0 {
		d.Fr = d.frames[d.Depth-1]
	}
}

// Full reports whether the open list or map would pass the limit of its size with the item that Count
// has counted last.
func (d *Decoder) Full() bool { return uint64(d.Fr.Count)*uint64(d.Fr.Next) > arena.MaxListBytes }

// Item stages the next element of the open list, which Count has counted, for the value at pos.
func (d *Decoder) Item() (Slot, Fault) {
	fr := &d.Fr
	if d.Full() {
		return Slot{}, Fault{TooLarge, d.Pos}
	}
	w, f := d.Push(fr.Next, d.Pos)
	if f.Ok() && w != fr.Base+fr.Count*fr.Next {
		panic("laze: list staging out of step")
	}
	d.Level = uint32(fr.Level)
	return Slot{SpaceTop, w}, f
}

// SeeTag marks the tag of the open payload record as read, by the member whose value is at pos.
func (d *Decoder) SeeTag() {
	fields := uint32(0)
	if d.Fr.Ty != None {
		fields = d.Node(d.Fr.Ty).FieldCount()
	}
	d.see(fields)
}

// Case writes the case of the open variant n that the member k, whose value is at pos, names. It
// returns the node and slot of its payload, as SetCase does. A second member fails.
func (d *Decoder) Case(n Node, k Text) (Node, Slot, Fault) {
	if d.Fr.Count > 1 {
		if bytes.Equal(d.Bytes(k), n.Names().At(d.Fr.Aux)) {
			return n, Slot{}, Fault{DuplicateKey, d.Pos}
		}
		return n, Slot{}, Fault{WrongLength, d.Pos}
	}
	i, ok := n.Find(d.Bytes(k))
	d.Drop(k)
	if !ok {
		return n, Slot{}, Fault{UnknownCase, d.Pos}
	}
	d.Fr.Aux = i
	p, s := d.SetCase(n, i)
	return p, s, Fault{}
}

// SetCase writes case i of the open variant n, and returns the node and slot of its payload, whose Ty is
// None if it has none.
func (d *Decoder) SetCase(n Node, i uint32) (Node, Slot) {
	s := d.Fr.Slot()
	d.Put(s, uint64(i), n.DiscSize())
	d.Level = uint32(d.Fr.Level)
	return d.T.Case(n, i), s.Plus(n.PayloadOffset())
}

// Member marks field i of the open record r as read, by the member whose value is at pos, and returns
// its node and slot. A member that repeats a field is decoded over it. The record then fails when it
// closes, so what the field holds is never seen.
func (d *Decoder) Member(r Node, i uint32) (Node, Slot) {
	d.see(i)
	d.Fr.Next = i + 1
	d.Level = uint32(d.Fr.Level)
	f := d.T.Field(r, i)
	return f.Node, d.Fr.Slot().Plus(f.Offset)
}

// RestMember stages the member k, whose value is at pos, which no field of the open record r is named
// for, as an entry of the rest field. A key that the arena has no room for is reported at at. It returns
// the node and slot of the value.
func (d *Decoder) RestMember(r Node, k Text, at uint32) (Node, Slot, Fault) {
	i := r.Rest()
	if i == None {
		return r, Slot{}, Fault{UnknownKey, d.Pos}
	}
	e := d.T.Elem(d.T.Unboxed(d.T.Field(r, i).Node))
	key, f := d.ArenaStr(k, at)
	if !f.Ok() {
		return r, Slot{}, f
	}
	d.Drop(k)
	// The record counts all its members, so the entries are counted by what they have staged.
	size := e.Size()
	if n := (d.A.TopLen()-d.Fr.Base)/(size+4) + 1; uint64(n)*uint64(size) > arena.MaxListBytes {
		return r, Slot{}, Fault{TooLarge, d.Pos}
	}
	// The rest field, a map or entries list, is a level below the record.
	d.Level = uint32(d.Fr.Level) + 1
	return d.entry(e, key)
}

// Entry stages the next entry of the open map or entries list, whose value is at pos, with the bits
// key of its key. It returns the node and slot of the value.
func (d *Decoder) Entry(key uint64) (Node, Slot, Fault) {
	d.Level = uint32(d.Fr.Level)
	return d.entry(d.Node(d.Fr.Aux), key)
}

// entry stages an entry of type e, its key's bits, then a header, the position of its
// value, which a repeated key is reported at. The header follows the entry, so a walk from the
// frame's base meets it first. An entries list's element is a record, a level. A map's entry tuple is
// not.
func (d *Decoder) entry(e Node, key uint64) (Node, Slot, Fault) {
	size := e.Size()
	w, f := d.Push(size+4, d.Pos)
	if !f.Ok() {
		return e, Slot{}, f
	}
	s := Slot{SpaceTop, w}
	d.Put(s.Plus(size), uint64(d.Pos), 4)
	if e, s, f = d.Unbox(e, s, d.Pos); !f.Ok() {
		return e, s, f
	}
	if e.Kind() == meta.KindRecord {
		d.Level++
	}
	floor, kf := d.T.n, d.T.Field(e, 0)
	k, ks, f := d.Unbox(kf.Node, s.Plus(kf.Offset), d.Pos)
	if !f.Ok() {
		return k, ks, f
	}
	d.Put(ks, key, k.Size())
	d.T.Truncate(floor)
	v := d.T.Field(e, 1)
	return v.Node, s.Plus(v.Offset), Fault{}
}

// OpenTagged writes the case of the tagged variant n at s, whose object is at at, and opens its payload
// record. k is the text of its tag, which is at v, and first whether that is the first member, which is
// then marked as read. The members are in the payload record, two levels below what holds the variant,
// with or without a payload.
func (d *Decoder) OpenTagged(n Node, s Slot, k Text, v, at uint32, first bool) Fault {
	i, named := n.Find(d.Bytes(k))
	op := OpTagged
	if !named {
		if i = n.Fallback(); i == None {
			return Fault{UnknownCase, v}
		}
		// The tag is one of the record's fields.
		op = OpRecord
	}
	var tag uint64
	if !named && first {
		var f Fault
		if tag, f = d.ArenaStr(k, v); !f.Ok() {
			return f
		}
	}
	d.Drop(k)
	d.Put(s, uint64(i), n.DiscSize())
	r, rs, fields := d.T.Case(n, i), s, uint32(0)
	if r.Ty != None {
		var f Fault
		if r, rs, f = d.payload(r, s.Plus(n.PayloadOffset()), at); !f.Ok() {
			return f
		}
		fields = r.FieldCount()
	}
	d.OpenFrame(op, r.Ty, rs, n.Ty, 0, at)
	d.Fr.Level++
	var f Fault
	if d.Fr.Base, f = d.Push(d.Fr.bitsetLen(fields), at); !f.Ok() || !first {
		return f
	}
	bit := fields
	if !named {
		bit, _ = r.Find(n.Tag())
	}
	d.see(bit)
	d.Fr.Count, d.Fr.Next = 1, bit+1
	if named {
		return Fault{}
	}
	t := d.T.Field(r, bit)
	_, ts, f := d.Unbox(t.Node, rs.Plus(t.Offset), at)
	if f.Ok() {
		d.Put(ts, tag, 8)
	}
	return f
}

// payload follows the boxes from the record r at s, the payload of a tagged variant at at.
func (d *Decoder) payload(r Node, s Slot, at uint32) (Node, Slot, Fault) {
	r, s, f := d.Unbox(r, s, at)
	if f.Ok() && d.Level+1+r.Height() > MaxDepth {
		f = Fault{DepthLimit, at}
	}
	return r, s, f
}

// Shorthand writes the tagged variant n at s, whose text k at at stands for an object of the tag alone,
// as that case with an empty payload record.
func (d *Decoder) Shorthand(n Node, s Slot, k Text, at uint32) Fault {
	i, named := n.Find(d.Bytes(k))
	var tag uint64
	if !named {
		if i = n.Fallback(); i == None {
			return Fault{UnknownCase, at}
		}
		var f Fault
		if tag, f = d.ArenaStr(k, at); !f.Ok() {
			return f
		}
	}
	d.Drop(k)
	d.Put(s, uint64(i), n.DiscSize())
	r := d.T.Case(n, i)
	if r.Ty == None {
		return Fault{}
	}
	r, rs, f := d.payload(r, s.Plus(n.PayloadOffset()), at)
	if !f.Ok() {
		return f
	}
	floor, rest := d.T.n, r.Rest()
	for i := range r.FieldCount() {
		d.T.Truncate(floor)
		field := d.T.Field(r, i)
		u := d.T.Unboxed(field.Node)
		var x uint64
		switch {
		case i == rest:
			x = Pair(0, 0, d.T.Elem(u).Align())
		case !named && bytes.Equal(r.Names().At(i), n.Tag()):
			x = tag
		case u.Kind() != meta.KindOption:
			return Fault{MissingField, at}
		}
		_, fs, f := d.Unbox(field.Node, rs.Plus(field.Offset), at)
		if !f.Ok() {
			return f
		}
		if x != 0 {
			d.Put(fs, x, 8)
		}
	}
	return Fault{}
}

// Enum writes the case of the enum n at s that the text k at at names.
func (d *Decoder) Enum(n Node, s Slot, k Text, at uint32) Fault {
	i, ok := n.Find(d.Bytes(k))
	d.Drop(k)
	if !ok {
		return Fault{UnknownCase, at}
	}
	d.Put(s, uint64(i), n.Size())
	return Fault{}
}

// Flag sets the bit of the flags n at s that the text k at at names.
func (d *Decoder) Flag(n Node, s Slot, k Text, at uint32) Fault {
	i, ok := n.Find(d.Bytes(k))
	d.Drop(k)
	switch {
	case !ok:
		return Fault{UnknownCase, at}
	case d.TestAndSet(s, i):
		return Fault{DuplicateFlag, at}
	}
	return Fault{}
}

// Char writes the char at s that the text k at at is.
func (d *Decoder) Char(s Slot, k Text, at uint32) Fault {
	r, ok := Rune(d.Bytes(k))
	d.Drop(k)
	if !ok {
		return Fault{WrongLength, at}
	}
	d.Put(s, r, 4)
	return Fault{}
}

// intBits has how many bits hold the magnitude of an integer of each kind, one fewer when it has a
// sign, so an odd number.
var intBits = [...]uint8{
	meta.KindS8: 7, meta.KindU8: 8, meta.KindS16: 15, meta.KindU16: 16,
	meta.KindS32: 31, meta.KindU32: 32, meta.KindS64: 63, meta.KindU64: 64,
}

// IntBits returns the little-endian bits of the integer n of kind k, or of its complement, -1 - n,
// which every negative integer is of one n. It reports false if that is out of k's range.
func IntBits(k meta.Kind, complement bool, n uint64) (uint64, bool) {
	bits, flip := intBits[k], uint64(0)
	if complement {
		flip = math.MaxUint64
	}
	// Signs come in no order that a branch could predict. A kind without one takes no complement.
	return n ^ flip, n>>bits|flip&^-uint64(bits&1) == 0
}
