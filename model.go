package laze

import (
	"encoding/binary"

	"laze.build/laze/internal/offsets"
)

// Kind returns the name of the kind of t's node, as a schema's $type names it, such as "record"
// or "s64". An alias or a refinement has the kind of the type it names.
func (t Type) Kind() string { return t.Deref().node().Kind().String() }

// isType reports whether a node of kind k has values, as a rule, a sink, a source, an interface and
// a world do not.
func isType(k offsets.Kind) bool { return k <= offsets.KindBox || k == offsets.KindTrusted }

// isText reports whether a value of kind k is text: a string or a trusted type.
func isText(k offsets.Kind) bool { return k == offsets.KindString || k == offsets.KindTrusted }

func (t Type) node() *offsets.Node { return t.Linked.nodes.At(t.Index) }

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
	if !t.node().IsRef() {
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
		case !n.IsRef():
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

// New allocates a zero value of t in a, and returns its place. Once it is written, At returns the value.
func (t Type) New(a *Arena) (View, error) {
	n := t.Deref().node()
	return a.New(n.Size(), n.Align())
}

// Elem returns the type of the elements of t, a list, an option, a box, a sink or a source, or of the
// entries of a map, each a tuple of a key and a value. It panics for any other type.
func (t Type) Elem() Type {
	t = t.Deref()
	n := t.node()
	if n[offsets.NodeShape] != offsets.ShapeElem {
		panic("laze: a type without elements")
	}
	return t.child(n.Elem())
}

// child returns type i of t's layout, dereferenced.
func (t Type) child(i uint32) Type { return Type{t.Linked, i}.Deref() }
