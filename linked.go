package laze

import "laze.build/laze/internal/offsets"

// maxModels is the most schemas a path from a root passes through, so a link chain has at most 64
// hops (laze spec/schema.md Links).
const maxModels = 65

// Linked is a compiled package: its document, a value of laze:schema's schema; its layout, a value of
// laze:layout's layout with its JSON names and options; its compiled rules, a value of
// laze:program's program; its hash; and the Linked of each $use entry, in alias order. The three
// views are of one arena, the package's .laze file (laze spec/bundle.md). It comes from
// lazeschema.Build or generated code, and Validate, CopyAt, lazejson and lazeprogram trust it.
type Linked struct {
	Schema  View
	Layout  View
	Program View
	Hash    string // sha256:<hex> over the closure's documents (spec/schema.md Hash)
	Imports []*Linked
	nodes   offsets.Nodes // of Layout
}

// Nodes are the nodes of a layout, which only the packages of this library read.
type Nodes offsets.Nodes

// Nodes returns the nodes of l's layout.
func (l *Linked) Nodes() *Nodes { return (*Nodes)(&l.nodes) }

// Type is layout type Index of Linked. Two Types are equal when both fields are. The zero Type, which Lookup
// returns for a missing name, is no type, and lazejson.Decode and lazeprogram.NewRules panic on it.
type Type struct {
	Linked *Linked
	Index  uint32
}

// Value is a value of a type: its Type and the View of its bytes. The zero Value has neither, and every func
// that takes a Value panics on it.
type Value struct {
	Type Type
	View View
}

// VALUE returns v.
func (v Value) VALUE() Value { return v }

// WRAP returns the value of v's type at p.
func (v Value) WRAP(p View) Value { return Value{v.Type, p} }

// Typed is a value that knows its type: a generated struct, option or fixed list, such as shop.Order, or a Value. A
// Value serves for all other types, such as a list, and for those that only the running program knows.
//
//	func save[T laze.Typed[T]](a *laze.Arena, v T) error
type Typed[T any] interface {
	// VALUE returns the value and its type.
	VALUE() Value
	// WRAP returns the value of the same type at v. It does not use the view that it has.
	WRAP(v View) T
}

// Generated is a Typed that is not a Value: a generated struct, option or fixed list. Its zero value has its type
// too, so a func can take the type alone, as lazejson.Unmarshal does:
//
//	func load[T laze.Generated[T]](a *laze.Arena, name string) (T, error)
type Generated[T any] interface {
	~struct{ VIEW View }
	Typed[T]
}

// CompiledHeader and ProgramHeader are the first 8 bytes of a .laze file of a compiled schema, and
// of one of a program, which a template set compiles to: "LAZE", the format's version, 2, then the
// kind of the file, each a little-endian u16 (laze spec/bundle.md File).
const (
	CompiledHeader = "LAZE\x02\x00\x01\x00"
	ProgramHeader  = "LAZE\x02\x00\x02\x00"
)

// These are the offsets of a compiled schema's fields in its .laze file, and its size
// (laze spec/bundle.md Value).
const (
	compiledDocument = Reserved
	compiledLayout   = Reserved + 4
	compiledProgram  = Reserved + 8
	compiledHash     = Reserved + 12
	compiledSize     = 20
)

// Link returns the package of the .laze file file, linked to imports, the package of each of its
// $use entries in alias order. The file is trusted, as one that generated code embeds is. Link
// panics if the file lacks the header of this version or is not a package's, and checks nothing
// else. file is not copied, and must not change.
func Link(file []byte, imports []*Linked) Linked {
	if len(file) < Reserved+compiledSize || string(file[:Reserved]) != CompiledHeader {
		panic("laze: bad_header: not a .laze file of a compiled schema of version 2: run laze gen again")
	}
	a := OpenArena(file)
	at := func(off uint32) View {
		p := View{a, off}.U32(0)
		if p == 0 {
			panic("laze: null_box: a .laze file without its parts")
		}
		return View{a, p}
	}
	layout := at(compiledLayout)
	return Linked{
		Schema:  at(compiledDocument),
		Layout:  layout,
		Program: at(compiledProgram),
		Hash:    View{a, compiledHash}.Str(0).String(),
		Imports: imports,
		nodes:   offsets.NodesOf(file, layout.Offset),
	}
}

// Package returns the package's name, its document's $package.
func (l *Linked) Package() string { return l.Schema.At(offsets.SchemaPackage).Str(0).String() }

// Lookup returns the type declared as name, its declaration's node as at a use site, or the zero
// Type and false for a missing name or a declaration that is not a type.
func (l *Linked) Lookup(name string) (Type, bool) {
	i, ok := l.lookup(name)
	if !ok || i >= l.count() || !isType((Type{l, i}).node().Kind()) {
		return Type{}, false
	}
	return Type{l, i}, true
}

// LayoutHash returns the layout hash of the type declared as name, or false for a missing name or a
// declaration that is not a type. Two types with equal layout hashes, in one schema or two, have the
// same layout and the same field, case and flag names, so the bytes of a value of one can be read as
// the other. Their rules may differ, so bytes from elsewhere still need Validate and the rules of the
// type they are read as (laze spec/layout.md Layout hash).
func (l *Linked) LayoutHash(name string) ([32]byte, bool) {
	t, ok := l.Lookup(name)
	if !ok {
		return [32]byte{}, false
	}
	return [32]byte(l.Layout.At(offsets.Hashes).List(0).Index(t.Index, 32).bytes(0)), true
}
