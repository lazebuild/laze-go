package laze

import (
	"encoding/binary"

	"laze.build/laze/internal/offsets"
)

const (
	kindBool uint8 = iota
	kindS8
	kindU8
	kindS16
	kindU16
	kindS32
	kindU32
	kindS64
	kindU64
	kindF32
	kindF64
	kindChar
	kindString
	kindList
	kindRecord
	kindTuple
	kindVariant
	kindEnum
	kindOption
	kindResult
	kindMap
	kindFlags
	kindBox
	kindRule
	kindTrusted
	kindSink
	kindSource
	kindInterface
	kindWorld
)

var kindNames = [...]string{
	"bool", "s8", "u8", "s16", "u16", "s32", "u32", "s64", "u64", "f32", "f64", "char", "string",
	"list", "record", "tuple", "variant", "enum", "option", "result", "map", "flags", "box", "rule",
	"trusted", "sink", "source", "interface", "world",
}

// Kind returns the name of the kind of t's node, as a schema's $type names it, such as "record"
// or "s64". An alias or a refinement has the kind of the type it names.
func (t Type) Kind() string { return kindNames[t.Deref().node().kind()] }

// isType reports whether a node of kind k has values, as a rule, a sink, a source, an interface and
// a world do not.
func isType(k uint8) bool { return k <= kindBox || k == kindTrusted }

// isText reports whether a value of kind k is text: a string or a trusted type.
func isText(k uint8) bool { return k == kindString || k == kindTrusted }

// node is a layout node, read at fixed offsets. labels, elem, length, fieldCount, field, caseTy and
// discSize each read a part that only some kinds have, which the caller knows the node to have.
type node struct{ v View }

func (t Type) node() node {
	return node{t.Linked.Layout.At(offsets.Types).List(0).Index(t.Index, offsets.SizeofNode)}
}

func (n node) kind() uint8   { return n.v.U8(offsets.NodeKind) }
func (n node) size() uint32  { return n.v.U32(offsets.NodeSize) }
func (n node) align() uint32 { return uint32(n.v.U8(offsets.NodeAlign)) }
func (n node) isRef() bool   { return n.v.U8(offsets.NodeShape) == offsets.ShapeBase }

// payloadOffset returns where the payload of a variant, option or result starts in it.
func (n node) payloadOffset() uint32 { return n.align() }

// labels returns the number of cases of an enum, or of flags of a flags type.
func (n node) labels() uint32 { return n.v.U32(offsets.NodeLabels) }

// elem returns the element of a list or map, the payload of an option or box, or what a sink or a
// source takes.
func (n node) elem() uint32 { return n.v.U32(offsets.NodeElem) }

// length returns the length of a fixed list, or 0 for a list of any length.
func (n node) length() uint32 { return n.v.U32(offsets.NodeLen) }

// fieldCount returns the number of fields of a record or tuple.
func (n node) fieldCount() uint32 { return n.v.U32(offsets.NodeFields + 4) }

// field returns the offset and type of field i of a record or tuple.
func (n node) field(i uint32) (uint32, uint32) {
	f := n.v.At(offsets.NodeFields).List(0).Index(i, offsets.SizeofField)
	return f.U32(offsets.FieldOffset), f.U32(offsets.FieldType)
}

// caseTy returns the payload type of case i of a variant or result, if it has one.
func (n node) caseTy(i uint32) (uint32, bool) {
	c := n.v.At(offsets.NodeCases).List(0).Index(i, offsets.SizeofCase)
	return c.U32(offsets.OptionPayload), c.U8(0) != 0
}

// discSize returns the size of the discriminant of a variant or result.
func (n node) discSize() uint32 { return uint32(n.v.U8(offsets.NodeDiscSize)) }

// nodes is a schema's layout nodes, with their bytes taken once, so that Validate, which reads many,
// checks only a node's index.
type nodes struct {
	l    *Linked
	mem  []byte // the layout's arena
	list []byte // the nodes
}

func nodesOf(l *Linked) nodes {
	mem := l.Layout.Arena.Bytes()
	types := mem[l.Layout.Offset+offsets.Types:]
	return nodes{l, mem, mem[le32(types):][:le32(types[4:])*offsets.SizeofNode]}
}

func (s *nodes) at(i uint32) *[offsets.SizeofNode]byte {
	return (*[offsets.SizeofNode]byte)(s.list[i*offsets.SizeofNode:])
}

// field returns the offset and type of field i of record or tuple ty.
func (s *nodes) field(ty, i uint32) (uint32, uint32) {
	f := (*[offsets.SizeofField]byte)(s.mem[le32(s.at(ty)[offsets.NodeFields:])+i*offsets.SizeofField:])
	return le32(f[offsets.FieldOffset:]), le32(f[offsets.FieldType:])
}

func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

func (l *Linked) count() uint32 { return l.Layout.At(offsets.Types).U32(4) }

// lookup returns the declaration named name, by binary search of the schema's declarations.
func (l *Linked) lookup(name string) (uint32, bool) {
	decls := l.Schema.At(offsets.SchemaDecls)
	lo, hi := uint32(0), decls.U32(4)
	for lo < hi {
		mid := lo + (hi-lo)/2
		switch c := decls.List(0).Index(mid, offsets.SizeofDecl).Str(0).CompareString(name); {
		case c < 0:
			lo = mid + 1
		case c > 0:
			hi = mid
		default:
			return mid, true
		}
	}
	return 0, false
}

// Deref returns the type t names, which is t itself for a data node, or the end of its chain of
// aliases, refinements and import stubs.
func (t Type) Deref() Type {
	if !t.node().isRef() {
		return t
	}
	return t.follow()
}

// follow walks a reference chain of at most 64 import hops, and between them at most a layout's
// node count of local ones.
func (t Type) follow() Type {
	imports, local := 0, uint32(0)
	for {
		n := t.node()
		switch {
		case !n.isRef():
			return t
		case n.v.U8(offsets.NodeBase) != offsets.BaseImport:
			if local++; local > t.Linked.count() {
				panic("laze: reference loop")
			}
			t.Index = n.v.U32(offsets.NodeTarget)
			continue
		}
		if imports++; imports == maxModels {
			panic("laze: link chain longer than 64")
		}
		from := n.v.U32(offsets.NodeFrom)
		if from >= uint32(len(t.Linked.Imports)) {
			panic("laze: link to a missing import")
		}
		t, local = Type{t.Linked.Imports[from], n.v.U32(offsets.NodeDecl)}, 0
	}
}

// New allocates a zero value of t in a, as a generated NewX does.
func (t Type) New(a *Arena) (View, error) {
	n := t.Deref().node()
	return a.New(n.size(), n.align())
}

// Elem returns the type of the elements of t, a list, an option, a box, a sink or a source, or of the
// entries of a map, each a tuple of a key and a value. It panics for any other type.
func (t Type) Elem() Type {
	t = t.Deref()
	n := t.node()
	if n.v.U8(offsets.NodeShape) != offsets.ShapeElem {
		panic("laze: a type without elements")
	}
	return t.child(n.elem())
}

// child returns type i of t's layout, dereferenced.
func (t Type) child(i uint32) Type { return Type{t.Linked, i}.Deref() }

func isSigned(k uint8) bool { return k == kindS8 || k == kindS16 || k == kindS32 || k == kindS64 }
