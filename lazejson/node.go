package lazejson

import (
	"bytes"
	"math/bits"

	"laze.build/laze"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/order"
	meta "laze.build/laze/internal/schema"
)

// The codec reads each layout node in place (laze spec/layout.md), and a node's JSON record only
// for a node with JSON names or options. Nothing is built ahead.

// maxChain bounds a chain of boxes, options and untagged variants followed without reading a token.
// A chain of boxes meets no node twice, as a cycle of them has no value.
const maxChain = 1 << 16

// A type is a slot of the call's models and a node index, packed as slot<<slotShift | index. A
// layout's node list is under 2^28 bytes, 40 bytes a node, so an index is below 2^23.
const slotShift = 24

func typeOf(m, i uint32) uint32 { return m<<slotShift | i }

// maxModels is the most schemas a path from a root passes through (laze spec/schema.md Links).
const maxModels = 65

// models are the schemas a call has reached, by slot. Slot 0 is the root's. A frame keeps the slots
// in use when it opened, its floor, and each step truncates to its frame's floor, as does each field
// of a record a step walks. The slots in use are then the schemas of one path through the import
// graph, at most maxModels.
type models struct {
	s [maxModels]*laze.Linked
	n uint32
}

// reset makes t's schema the only one in use, and returns its data node.
func (t *models) reset(ty laze.Type) uint32 {
	t.s[0], t.n = ty.Linked, 1
	return t.chase(ty.Index)
}

func (t *models) truncate(n uint32) {
	if n < 1 || n > t.n {
		panic("laze: a models floor above its slots")
	}
	t.n = n
}

// slot returns l's slot, filling the next if it has none.
func (t *models) slot(l *laze.Linked) uint32 {
	for i := range t.n {
		if t.s[i] == l {
			return i
		}
	}
	if t.n == maxModels {
		panic("laze: more schemas in use than a path through imports holds")
	}
	t.s[t.n] = l
	t.n++
	return t.n - 1
}

// at returns node ty.
func (t *models) at(ty uint32) node {
	s := (*offsets.Nodes)(t.s[ty>>slotShift].Nodes())
	return node{s.At(ty & (1<<slotShift - 1)), s, ty}
}

// count returns the node count of ty's schema.
func (t *models) count(ty uint32) uint32 {
	return uint32(len(t.s[ty>>slotShift].Nodes().List) / offsets.SizeofNode)
}

// child returns node i of n's schema, dereferenced. That is the node itself for a data node, and
// otherwise the end of its chain of references, into imports too.
func (t *models) child(n node, i uint32) uint32 {
	if !n.s.At(i).IsRef() {
		return n.ty>>slotShift<<slotShift | i
	}
	return t.chase(n.ty>>slotShift<<slotShift | i)
}

// chase follows the chain of references from ty.
func (t *models) chase(ty uint32) uint32 {
	d := laze.Type{Linked: t.s[ty>>slotShift], Index: ty & (1<<slotShift - 1)}.Deref()
	return typeOf(t.slot(d.Linked), d.Index)
}

// elem returns a list's, map's, option's or box's element.
func (t *models) elem(n node) uint32 { return t.child(n, n.Elem()) }

// field is a record's or tuple's field: its type and offset.
type field struct{ ty, offset uint32 }

// field returns field i of a record or tuple.
func (t *models) field(n node, i uint32) field {
	offset, x := n.s.Field(n.ty&(1<<slotShift-1), i)
	return field{t.child(n, x), offset}
}

// caseTy returns the payload of case i of a variant or result, or none.
func (t *models) caseTy(n node, i uint32) uint32 {
	p, ok := n.s.Case(n.ty&(1<<slotShift-1), i)
	if !ok {
		return none
	}
	return t.child(n, p)
}

// unboxed returns the type ty reaches through boxes.
func (t *models) unboxed(ty uint32) uint32 {
	ty, _, _ = t.boxes(ty)
	return ty
}

// boxes returns the type ty reaches through boxes, how many it passes, and the bytes of their regions.
func (t *models) boxes(ty uint32) (to, count uint32, regions uint64) {
	for range maxChain {
		n := t.at(ty)
		if count > 0 {
			regions += uint64(n.Size())
		}
		if n.Kind() != offsets.KindBox {
			return ty, count, regions
		}
		ty, count = t.elem(n), count+1
	}
	panic("laze: a cycle of boxes")
}

// keyPath is the way from an entry's bytes to its key, field 0 of the entry: the boxes around the
// entry, the key's offset in it, the boxes around the key and the bytes of their regions, and the key's kind.
type keyPath struct {
	kind              offsets.Kind
	outer, off, inner uint32
	regions           uint64
}

// keyPath returns the way to the key of an entry of type ty. It leaves no slot in use.
func (t *models) keyPath(ty uint32) keyPath {
	n := t.n
	r, outer, _ := t.boxes(ty)
	f := t.field(t.at(r), 0)
	k, inner, regions := t.boxes(f.ty)
	kind := t.at(k).Kind()
	t.truncate(n)
	return keyPath{kind, outer, f.offset, inner, regions}
}

// key returns the key of the entry whose bytes start b, through boxes into mem.
func (p keyPath) key(mem, b []byte) key {
	for range p.outer {
		b = mem[le32(b):]
	}
	b = b[p.off:]
	for range p.inner {
		b = mem[le32(b):]
	}
	return order.Read(p.kind, mem, b)
}

// node is a layout node with the nodes of its layout and its type.
type node struct {
	*offsets.Node
	s  *offsets.Nodes
	ty uint32
}

// json returns the node's JSON record, or nil when it has no names and no options.
func (n node) json() *[offsets.SizeofNodeJson]byte {
	b := n.Node[offsets.NodeJson:]
	if b[0] == 0 {
		return nil
	}
	return (*[offsets.SizeofNodeJson]byte)(n.s.Mem[le32(b[4:]):])
}

// name returns name i, which is a field's JSON name, a case's or a flag's.
func (n node) name(i uint32) []byte { return name(n.s.Mem, n.json(), i) }

func name(mem []byte, j *[offsets.SizeofNodeJson]byte, i uint32) []byte {
	return str(mem, list(mem, j[offsets.NodeJsonNames:], 8)[i*8:])
}

// str returns the bytes of the string whose (pointer, length) pair starts b.
func str(mem, b []byte) []byte { return mem[le32(b):][:le32(b[4:])] }

// nameCount returns how many names the node has.
func (n node) nameCount() uint32 {
	if j := n.json(); j != nil {
		return le32(j[offsets.NodeJsonNames+4:])
	}
	return 0
}

// rest returns a record's rest field, or none.
func (n node) rest() uint32 {
	if j := n.json(); j != nil {
		if r, ok := opt(j[offsets.NodeJsonRest:]); ok {
			return r
		}
	}
	return none
}

// fallback returns a variant's fallback case, or none.
func (n node) fallback() uint32 {
	if j := n.json(); j != nil {
		if r, ok := opt(j[offsets.NodeJsonFallback:]); ok {
			return r
		}
	}
	return none
}

// tag returns a tagged variant's tag, or nil.
func (n node) tag() []byte {
	j := n.json()
	if j == nil || j[offsets.NodeJsonTag] == 0 {
		return nil
	}
	return n.s.Mem[le32(j[offsets.NodeJsonTag+4:]):][:le32(j[offsets.NodeJsonTag+8:])]
}

// class returns the case an untagged variant takes for JSON class c, or none. The classes are null,
// bool, number, string, array and object.
func (n node) class(c int) uint32 {
	if r, ok := opt(list(n.s.Mem, n.json()[offsets.NodeJsonClasses:], 8)[c*8:]); ok {
		return r
	}
	return none
}

func (n node) flag(at int) bool {
	j := n.json()
	return j != nil && j[at] != 0
}

func (n node) shorthand() bool { return n.flag(offsets.NodeJsonShorthand) }
func (n node) untagged() bool  { return n.flag(offsets.NodeJsonUntagged) }
func (n node) entries() bool   { return n.flag(offsets.NodeJsonEntries) }

// base64 returns a list's base64 alphabet, if it has one.
func (n node) base64() (meta.Base64, bool) {
	j := n.json()
	if j == nil || j[offsets.NodeJsonBase64] == 0 {
		return 0, false
	}
	return meta.Base64(j[offsets.NodeJsonBase64+1]), true
}

func (n node) hasBase64() bool {
	_, ok := n.base64()
	return ok
}

// find returns the index of the name k (laze spec/layout.md Lookup). The build leaves an empty
// slot within probes.
func (n node) find(k []byte) (uint32, bool) {
	j := n.json()
	if j == nil {
		return 0, false
	}
	return find(n.s.Mem, j, k)
}

func find(mem []byte, j *[offsets.SizeofNodeJson]byte, k []byte) (uint32, bool) {
	slots := list(mem, j[offsets.NodeJsonSlots:], 4)
	count := uint32(len(slots) / 4)
	if count == 0 {
		return 0, false
	}
	x := nameHash(k, le32(j[offsets.NodeJsonSeed:])) >> j[offsets.NodeJsonShift]
	for range le32(j[offsets.NodeJsonProbes:]) {
		s := le32(slots[x*4:])
		if s == 0 {
			return 0, false
		}
		if bytes.Equal(name(mem, j, s-1), k) {
			return s - 1, true
		}
		x = (x + 1) & (count - 1)
	}
	panic("laze: a lookup probe without an empty slot")
}

// fieldNamed returns the record field named k. That is field next, the one after the last match,
// when its name is k, since encoders write declaration order. Otherwise it is a lookup.
func (n node) fieldNamed(next uint32, k []byte) (uint32, bool) {
	j := n.json()
	if j == nil {
		return 0, false
	}
	if next < n.FieldCount() {
		p := name(n.s.Mem, j, next)
		// Names of one length often differ in their last byte, which is cheaper than a call to compare.
		if l := len(p); l == len(k) && (l == 0 || p[l-1] == k[l-1]) && bytes.Equal(p, k) {
			if r, ok := opt(j[offsets.NodeJsonRest:]); !ok || r != next {
				return next, true
			}
		}
	}
	return find(n.s.Mem, j, k)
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
