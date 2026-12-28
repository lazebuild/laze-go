package codec

import (
	"bytes"
	"encoding/binary"
	"math/bits"

	"laze.build/laze"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/order"
	meta "laze.build/laze/internal/schema"
)

// The codecs read each layout node in place (laze spec/layout.md), and a node's JSON record only
// for a node with JSON names or options. Nothing is built ahead.

// jsonSize is the size of layout.json's nodeJson. A node is taken as a *[offsets.SizeofNode]byte,
// so its fixed members are reads at constant offsets that need no check.
const jsonSize = 68

// These are the offsets of the members of a nodeJson, as lazelayout lays them out. node_test
// checks them against the views.
const (
	atNames     = 0
	atSlots     = 8
	atSeed      = 16
	atProbes    = 20
	atRest      = 24
	atFallback  = 32
	atTag       = 40
	atClasses   = 52
	atShift     = 60
	atShorthand = 61
	atUntagged  = 62
	atEntries   = 63
	atBase64    = 64
)

// maxChain bounds a chain of boxes, options and untagged variants followed without reading an item.
// A chain of boxes meets no node twice, as a cycle of them has no value.
const maxChain = 1 << 16

// A type is a slot of the call's models and a node index, packed as slot<<slotShift | index. A
// layout's node list is under 2^28 bytes, 40 bytes a node, so an index is below 2^23.
const slotShift = 24

func typeOf(m, i uint32) uint32 { return m<<slotShift | i }

// maxModels is the most schemas a path from a root passes through (laze spec/schema.md Links).
const maxModels = 65

// schema is a slot's schema, with its layout's node list taken once.
type schema struct {
	l     *laze.Linked
	mem   []byte
	nodes []byte
}

func schemaOf(l *laze.Linked) schema {
	mem := l.Layout.Arena.Bytes()
	at := l.Layout.Offset + offsets.Types
	ptr, n := le32(mem[at:]), le32(mem[at+4:])
	return schema{l, mem, mem[ptr : ptr+n*offsets.SizeofNode]}
}

// Models are the schemas a call has reached, by slot. Slot 0 is the root's. A frame keeps the slots
// in use when it opened, its floor, and each step truncates to its frame's floor, as does each field
// of a record a step walks. The slots in use are then the schemas of one path through the import
// graph, at most maxModels.
type Models struct {
	s [maxModels]schema
	n uint32
}

// Reset drops the schemas but root.
func (t *Models) Reset(root *laze.Linked) {
	t.s[0], t.n = schemaOf(root), 1
}

// InUse returns how many slots are in use, a floor for Truncate.
func (t *Models) InUse() uint32 { return t.n }

// Truncate drops the slots from floor n on.
func (t *Models) Truncate(n uint32) {
	if n < 1 || n > t.n {
		panic("laze: a models floor above its slots")
	}
	t.n = n
}

// slot returns l's slot, filling the next if it has none.
func (t *Models) slot(l *laze.Linked) uint32 {
	for i := range t.n {
		if t.s[i].l == l {
			return i
		}
	}
	if t.n == maxModels {
		panic("laze: more schemas in use than a path through imports holds")
	}
	t.s[t.n] = schemaOf(l)
	t.n++
	return t.n - 1
}

// At returns node ty.
func (t *Models) At(ty uint32) Node {
	s := &t.s[ty>>slotShift]
	return Node{s, (*[offsets.SizeofNode]byte)(s.nodes[(ty&(1<<slotShift-1))*offsets.SizeofNode:]), ty}
}

// count returns the node count of s.
func (s *schema) count() uint32 { return uint32(len(s.nodes) / offsets.SizeofNode) }

// child returns node i of n's schema, dereferenced. That is the node itself for a data node, and
// otherwise the end of its chain of references, into imports too.
func (t *Models) child(n Node, i uint32) Node {
	l := (*[offsets.SizeofNode]byte)(n.s.nodes[i*offsets.SizeofNode:])
	ty := n.Ty>>slotShift<<slotShift | i
	if l[offsets.NodeShape] == offsets.ShapeBase {
		return t.At(t.Chase(ty))
	}
	return Node{n.s, l, ty}
}

// Chase follows the chain of references from ty.
func (t *Models) Chase(ty uint32) uint32 {
	m, i := ty>>slotShift, ty&(1<<slotShift-1)
	s := &t.s[m]
	for range len(s.nodes)/offsets.SizeofNode + 1 {
		n := (*[offsets.SizeofNode]byte)(s.nodes[i*offsets.SizeofNode:])
		switch {
		case n[offsets.NodeShape] != offsets.ShapeBase:
			return typeOf(m, i)
		case n[offsets.NodeBase] != offsets.BaseImport:
			i = le32(n[offsets.NodeTarget:])
		default:
			d := laze.Type{Linked: s.l, Index: i}.Deref()
			return typeOf(t.slot(d.Linked), d.Index)
		}
	}
	panic("laze: a reference loop")
}

// Elem returns a list's, map's, option's or box's element.
func (t *Models) Elem(n Node) Node { return t.child(n, le32(n.l[offsets.NodeElem:])) }

// Field is a record's or tuple's field: the node of its type, and its offset.
type Field struct {
	Node
	Offset uint32
}

// Field returns field i of a record or tuple.
func (t *Models) Field(n Node, i uint32) Field {
	p := le32(n.l[offsets.NodeFields:]) + i*offsets.SizeofField
	f := (*[offsets.SizeofField]byte)(n.s.mem[p:])
	x, off := le32(f[4:]), le32(f[:])
	// This is child, whose common case is kept in the call that every field takes.
	if l := (*[offsets.SizeofNode]byte)(n.s.nodes[x*offsets.SizeofNode:]); l[offsets.NodeShape] != offsets.ShapeBase {
		return Field{Node{n.s, l, n.Ty>>slotShift<<slotShift | x}, off}
	}
	return Field{t.child(n, x), off}
}

// Case returns the payload of case i of a variant or result, whose Ty is None if it has none.
func (t *Models) Case(n Node, i uint32) Node {
	p, ok := opt(list(n.s.mem, n.l[offsets.NodeCases:], 8)[i*8:])
	if !ok {
		return Node{Ty: None}
	}
	return t.child(n, p)
}

// ClassCase returns the case that an untagged variant takes for a value of class c, or None. It leaves no
// slot in use.
func (t *Models) ClassCase(n Node, c Class) uint32 {
	switch c {
	case ClassNone:
		return None
	case ClassBytes:
		if i := n.class(ClassString); i != None {
			floor := t.n
			takes := t.IsBytes(t.Unboxed(t.Case(n, i)))
			t.Truncate(floor)
			if takes {
				return i
			}
		}
		c = ClassArray
	}
	return n.class(c)
}

// IsBytes reports whether n is a list of u8.
func (t *Models) IsBytes(n Node) bool {
	return n.Kind() == meta.KindList && t.Elem(n).Kind() == meta.KindU8
}

// Unboxed returns the node that n reaches through boxes.
func (t *Models) Unboxed(n Node) Node {
	if n.Kind() == meta.KindBox {
		n, _ = t.boxes(n)
	}
	return n
}

// boxes returns the node that n reaches through boxes, and how many it passes.
func (t *Models) boxes(n Node) (Node, uint32) {
	for i := range uint32(maxChain) {
		if n.Kind() != meta.KindBox {
			return n, i
		}
		n = t.Elem(n)
	}
	panic("laze: a cycle of boxes")
}

// KeyPath is the way from an entry's bytes to its key, field 0 of the entry: the boxes around the
// entry, the key's offset in it, the boxes around the key, and the key's kind.
type KeyPath struct {
	Kind              meta.Kind
	outer, off, inner uint32
}

// KeyPath returns the way to the key of an entry of type ty. It leaves no slot in use.
func (t *Models) KeyPath(ty uint32) KeyPath {
	floor := t.n
	r, outer := t.boxes(t.At(ty))
	f := t.Field(r, 0)
	k, inner := t.boxes(f.Node)
	t.Truncate(floor)
	return KeyPath{k.Kind(), outer, f.Offset, inner}
}

var orderKinds = [...]order.Kind{
	meta.KindBool: order.Bool, meta.KindS8: order.S8, meta.KindU8: order.U8,
	meta.KindS16: order.S16, meta.KindU16: order.U16, meta.KindS32: order.S32,
	meta.KindU32: order.U32, meta.KindS64: order.S64, meta.KindU64: order.U64,
	meta.KindChar: order.Char, meta.KindString: order.String,
}

// Key returns the key of the entry whose bytes start b, through boxes into mem. It is ordered as
// laze spec/schema.md orders a map's entries.
func (p KeyPath) Key(mem, b []byte) order.Key {
	for range p.outer {
		b = mem[le32(b):]
	}
	b = b[p.off:]
	for range p.inner {
		b = mem[le32(b):]
	}
	return order.Read(orderKinds[p.Kind], mem, b)
}

// Node is a layout node as the codecs read it, in the file. Len, DiscSize and FieldCount, and Elem,
// Field and Case of Models, each read a part that only some kinds have, which the caller knows the
// node to have.
type Node struct {
	s  *schema
	l  *[offsets.SizeofNode]byte
	Ty uint32
}

func (n Node) Kind() meta.Kind { return meta.Kind(n.l[offsets.NodeKind]) }
func (n Node) Height() uint32  { return uint32(n.l[offsets.NodeHeight]) }
func (n Node) Size() uint32    { return le32(n.l[offsets.NodeSize:]) }
func (n Node) Align() uint32   { return uint32(n.l[offsets.NodeAlign]) }

// IsLeaf reports whether a value of kind k is one token of any format, a primitive or an enum.
func IsLeaf(k meta.Kind) bool { return k <= meta.KindString || k == meta.KindEnum }

// PayloadOffset returns where the payload of a variant, option or result starts in it.
func (n Node) PayloadOffset() uint32 { return n.Align() }

// Len returns the length of a fixed list, or 0 for a list of any length.
func (n Node) Len() uint32 { return le32(n.l[offsets.NodeLen:]) }

// DiscSize returns the size of the discriminant of a variant or result.
func (n Node) DiscSize() uint32 { return uint32(n.l[offsets.NodeDiscSize]) }

// FieldCount returns a record's or tuple's field count.
func (n Node) FieldCount() uint32 { return le32(n.l[offsets.NodeFields+4:]) }

// json returns the node's JSON record, or nil when it has no names and no options.
func (n Node) json() *[jsonSize]byte {
	b := n.l[offsets.NodeJSON:]
	if b[0] == 0 {
		return nil
	}
	return (*[jsonSize]byte)(n.s.mem[le32(b[4:]):])
}

// Names are the JSON names of a record's fields, a variant's or enum's cases, or flags.
type Names struct{ mem, list []byte }

// At returns name i.
func (s Names) At(i uint32) []byte {
	b := s.list[i*8:]
	return s.mem[le32(b):][:le32(b[4:])]
}

// Len returns how many names there are.
func (s Names) Len() uint32 { return uint32(len(s.list) / 8) }

// Names returns the names of a node that has some.
func (n Node) Names() Names { return Names{n.s.mem, list(n.s.mem, n.json()[atNames:], 8)} }

// Rest returns a record's rest field, or None.
func (n Node) Rest() uint32 {
	if j := n.json(); j != nil {
		if r, ok := opt(j[atRest:]); ok {
			return r
		}
	}
	return None
}

// Fallback returns a variant's fallback case, or None.
func (n Node) Fallback() uint32 {
	if j := n.json(); j != nil {
		if r, ok := opt(j[atFallback:]); ok {
			return r
		}
	}
	return None
}

// Tag returns a tagged variant's tag, or nil.
func (n Node) Tag() []byte {
	j := n.json()
	if j == nil || j[atTag] == 0 {
		return nil
	}
	return n.s.mem[le32(j[atTag+4:]):][:le32(j[atTag+8:])]
}

// class returns the case an untagged variant takes for JSON class c, or None.
func (n Node) class(c Class) uint32 {
	if r, ok := opt(list(n.s.mem, n.json()[atClasses:], 8)[uint32(c)*8:]); ok {
		return r
	}
	return None
}

func (n Node) flag(at int) bool {
	j := n.json()
	return j != nil && j[at] != 0
}

func (n Node) Shorthand() bool { return n.flag(atShorthand) }
func (n Node) Untagged() bool  { return n.flag(atUntagged) }
func (n Node) Entries() bool   { return n.flag(atEntries) }

// Base64 returns a list's base64 alphabet, if it has one.
func (n Node) Base64() (meta.Base64, bool) {
	j := n.json()
	if j == nil || j[atBase64] == 0 {
		return 0, false
	}
	return meta.Base64(j[atBase64+1]), true
}

// HasBase64 reports whether a list has a base64 alphabet.
func (n Node) HasBase64() bool {
	_, ok := n.Base64()
	return ok
}

// Find returns the index of the name k (laze spec/layout.md Lookup). The build leaves an empty
// slot within probes.
func (n Node) Find(k []byte) (uint32, bool) {
	j := n.json()
	if j == nil {
		return 0, false
	}
	slots := list(n.s.mem, j[atSlots:], 4)
	count := uint32(len(slots) / 4)
	if count == 0 {
		return 0, false
	}
	names := Names{n.s.mem, list(n.s.mem, j[atNames:], 8)}
	x := nameHash(k, le32(j[atSeed:])) >> j[atShift]
	for range le32(j[atProbes:]) {
		s := le32(slots[x*4:])
		if s == 0 {
			return 0, false
		}
		if bytes.Equal(names.At(s-1), k) {
			return s - 1, true
		}
		x = (x + 1) & (count - 1)
	}
	panic("laze: a lookup probe without an empty slot")
}

// FieldNamed returns the record field named k. That is field next, the one after the last match,
// when its name is k, since encoders write declaration order. Otherwise it is a lookup.
func (n Node) FieldNamed(next uint32, k []byte) (uint32, bool) {
	if n.IsField(next, k) {
		return next, true
	}
	return n.Find(k)
}

// IsField reports whether field i of a record, if it has one, is named k. The rest field has no name.
func (n Node) IsField(i uint32, k []byte) bool {
	j := n.json()
	if j == nil || i >= n.FieldCount() {
		return false
	}
	p := Names{n.s.mem, list(n.s.mem, j[atNames:], 8)}.At(i)
	// Names of one length often differ in their last byte, which is cheaper than a call to compare.
	l := len(p)
	if l != len(k) || l > 0 && p[l-1] != k[l-1] || !bytes.Equal(p, k) {
		return false
	}
	r, ok := opt(j[atRest:])
	return !ok || r != i
}

// nameHash is laze spec/layout.md Hash, with rounds over k's 4-byte words, then its tail.
func nameHash(k []byte, seed uint32) uint32 {
	n := len(k)
	h := seed ^ uint32(n)
	round := func(w uint32) { h = (bits.RotateLeft32(h, 5) ^ w) * 0x9E3779B1 }
	i := 0
	for ; i+4 <= n; i += 4 {
		round(le32(k[i:]))
	}
	switch {
	case i == n:
	case n < 4:
		round(uint32(k[0]) | uint32(k[n>>1])<<8 | uint32(k[n-1])<<16)
	default:
		round(le32(k[n-4:]))
	}
	return h
}

// opt reads an option<u32>: a discriminant byte, then the value at 4.
func opt(b []byte) (uint32, bool) {
	if b[0] == 0 {
		return 0, false
	}
	return le32(b[4:]), true
}

// list returns the bytes of the list whose (pointer, length) pair starts b, size bytes an element.
func list(mem, b []byte, size uint32) []byte {
	p := le32(b)
	return mem[p : p+le32(b[4:])*size]
}

func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
