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

// node is a layout node, read at fixed offsets. labels, elem, length, fieldCount and discSize each read a
// part that only some kinds have, which the caller knows the node to have.
type node [offsets.SizeofNode]byte

func (t Type) node() *node { return (*node)(t.Linked.nodes.At(t.Index)) }

func (n *node) kind() uint8   { return n[offsets.NodeKind] }
func (n *node) size() uint32  { return le32(n[offsets.NodeSize:]) }
func (n *node) align() uint32 { return uint32(n[offsets.NodeAlign]) }
func (n *node) isRef() bool   { return n[offsets.NodeShape] == offsets.ShapeBase }

// payloadOffset returns where the payload of a variant, option or result starts in it.
func (n *node) payloadOffset() uint32 { return n.align() }

// labels returns the number of cases of an enum, or of flags of a flags type.
func (n *node) labels() uint32 { return le32(n[offsets.NodeLabels:]) }

// elem returns the element of a list or map, the payload of an option or box, or what a sink or a
// source takes.
func (n *node) elem() uint32 { return le32(n[offsets.NodeElem:]) }

// length returns the length of a fixed list, or 0 for a list of any length.
func (n *node) length() uint32 { return le32(n[offsets.NodeLen:]) }

// fieldCount returns the number of fields of a record or tuple.
func (n *node) fieldCount() uint32 { return le32(n[offsets.NodeFields+4:]) }

// discSize returns the size of the discriminant of a variant or result.
func (n *node) discSize() uint32 { return uint32(n[offsets.NodeDiscSize]) }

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
		case n[offsets.NodeBase] != offsets.BaseImport:
			if local++; local > t.Linked.count() {
				panic("laze: reference loop")
			}
			t.Index = le32(n[offsets.NodeTarget:])
			continue
		}
		if imports++; imports == maxModels {
			panic("laze: link chain longer than 64")
		}
		from := le32(n[offsets.NodeFrom:])
		if from >= uint32(len(t.Linked.Imports)) {
			panic("laze: link to a missing import")
		}
		t, local = Type{t.Linked.Imports[from], le32(n[offsets.NodeDecl:])}, 0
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
	if n[offsets.NodeShape] != offsets.ShapeElem {
		panic("laze: a type without elements")
	}
	return t.child(n.elem())
}

// child returns type i of t's layout, dereferenced.
func (t Type) child(i uint32) Type { return Type{t.Linked, i}.Deref() }

func isSigned(k uint8) bool { return k == kindS8 || k == kindS16 || k == kindS32 || k == kindS64 }
