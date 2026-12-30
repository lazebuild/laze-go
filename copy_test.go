package laze_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazejson"
)

// bookLayout builds a layout.json#layout with imports "h" and "", a record node with two fields, whose
// checks list pointer is 0, and a list node.
func bookLayout(a *laze.Arena) layout.Layout {
	l := lazetest.Must(layout.NewLayout(a))
	imports := lazetest.Must(layout.NewStringList(a, 2))
	imports.Set(0, lazetest.Must(a.NewString("h")))
	imports.Set(1, lazetest.Must(a.NewString("")))
	l.SetImports(imports)
	types := lazetest.Must(layout.NewNodeList(a, 2))
	l.SetTypes(types)
	n := types.At(0)
	n.SetKind(layout.NodeKindRecord)
	fs := lazetest.Must(layout.NewNodeFieldList(a, 2))
	for i, f := range fs.All() {
		f.SetOffset(8 * i)
		f.SetType(12)
	}
	n.Shape().SetRecord().SetFields(fs)
	n = types.At(1)
	n.SetKind(layout.NodeKindList)
	n.Shape().SetElem().SetType(7)
	return l
}

func checkBook(t *testing.T, l layout.Layout) {
	t.Helper()
	record, list := l.Types().At(0), l.Types().At(1)
	parts, isRecord := record.Shape().Record()
	var offsets []uint32
	for _, f := range parts.Fields().All() {
		offsets = append(offsets, f.Offset())
	}
	elem, isElem := list.Shape().Elem()
	if l.Imports().At(0).String() != "h" || record.Kind() != layout.NodeKindRecord || !isRecord || !slices.Equal(offsets, []uint32{0, 8}) {
		t.Errorf("record %v %v, offsets %v", record.Kind(), isRecord, offsets)
	}
	if list.Kind() != layout.NodeKindList || !isElem || elem.Type() != 7 {
		t.Errorf("list %v %v of %d", list.Kind(), isElem, elem.Type())
	}
}

func TestCopy(t *testing.T) {
	a := lazetest.Arena()
	n := bookLayout(a)
	dst := lazetest.Arena()
	c := layout.Layout{VIEW: lazetest.Must(lazetest.Copy(dst, n.VALUE())).View}
	if c.VIEW.Offset != laze.Reserved {
		t.Fatalf("copy at %d", c.VIEW.Offset)
	}
	checkBook(t, c)
	if p := c.Imports().At(1).Offset(); p != 1 {
		t.Errorf("empty string pointer %d, want 1", p)
	}
	if r, _ := c.Types().At(0).Shape().Record(); r.Checks().L.Offset() != 4 {
		t.Errorf("empty list pointer %d, want 4", r.Checks().L.Offset())
	}
	again := lazetest.Arena()
	lazetest.Must(lazetest.Copy(again, c.VALUE()))
	if !bytes.Equal(again.Bytes(), dst.Bytes()) {
		t.Error("copying a copy changed its bytes")
	}
}

// The copy goes into the source's own arena.
func TestCopySameArena(t *testing.T) {
	a := lazetest.Arena()
	n := bookLayout(a)
	c := layout.Layout{VIEW: lazetest.Must(lazetest.Copy(a, n.VALUE())).View}
	checkBook(t, n)
	checkBook(t, c)
	if err := laze.Validate(lazetest.Arena(), c.VALUE()); err != nil {
		t.Fatal(err)
	}
	if c.VIEW.Offset <= n.VIEW.Offset {
		t.Errorf("copy at %d, source at %d", c.VIEW.Offset, n.VIEW.Offset)
	}
}

// CopyAt writes into a slot allocated before the copy's regions, in another arena and in the
// source's own.
func TestCopyAt(t *testing.T) {
	a := lazetest.Arena()
	n := bookLayout(a)
	for _, dst := range []*laze.Arena{lazetest.Arena(), a} {
		slot := lazetest.Must(layout.NewLayout(dst))
		if err := laze.CopyAt(slot.VIEW, n.VALUE()); err != nil {
			t.Fatal(err)
		}
		checkBook(t, n)
		checkBook(t, slot)
		if err := laze.Validate(lazetest.Arena(), slot.VALUE()); err != nil {
			t.Fatal(err)
		}
	}
}

// CopyAt takes a slot anywhere, also an element that a builder has staged.
func TestCopyAtSlot(t *testing.T) {
	a := lazetest.Arena()
	from := lazetest.Must(lazetest.Copy(a, bookLayout(lazetest.Arena()).VALUE()))
	same := func(what string, got laze.View) {
		t.Helper()
		again := lazetest.Arena()
		lazetest.Must(lazetest.Copy(again, laze.Value{Type: from.Type, View: got}))
		if !bytes.Equal(again.Bytes(), a.Bytes()) {
			t.Errorf("%s: the value differs", what)
		}
	}
	for _, before := range []string{"", "a", "eight by", "nine byte"} {
		dst := lazetest.Arena()
		lazetest.Must(dst.NewString(before))
		out := lazetest.Must(from.Type.New(dst))
		if err := laze.CopyAt(out, from); err != nil {
			t.Fatal(err)
		}
		same("after "+before, out)
	}
	n := meta.NodeOf(from.Type)
	dst := lazetest.Arena()
	b := dst.Build(n.Size(), uint32(n.Align()))
	for range 3 {
		if err := laze.CopyAt(lazetest.Must(b.Append()), from); err != nil {
			t.Fatal(err)
		}
	}
	list := lazetest.Must(b.Finish())
	for i := range list.Len() {
		same("a staged element", list.Index(i, n.Size()))
	}

	if n := testing.AllocsPerRun(10, func() {
		dst.Reset()
		if err := laze.CopyAt(lazetest.Must(from.Type.New(dst)), from); err != nil {
			t.Error(err)
		}
	}); n != 0 {
		t.Errorf("a warm copy allocates %v times", n)
	}
	for size := laze.Reserved + n.Size(); size < a.Len(); size++ {
		out := lazetest.Must(from.Type.New(laze.NewArena(make([]byte, size), 0)))
		if err := laze.CopyAt(out, from); err != laze.ErrTooLarge {
			t.Fatalf("in %d bytes: %v", size, err)
		}
	}
}

const copyRecord = `"rec":{"$type":"record","a":"string","b":{"$type":"list","of":"string"}}`

// copyRecordSrc returns {a: "hi", b: ["x", ""]} at 8, with the empty string's pointer 0.
func copyRecordSrc() []byte {
	b := make([]byte, 45)
	for _, w := range [][2]uint32{{8, 24}, {12, 2}, {16, 28}, {20, 2}, {28, 44}, {32, 1}} {
		binary.LittleEndian.PutUint32(b[w[0]:], w[1])
	}
	copy(b[24:], "hi")
	b[44] = 'x'
	return b
}

func TestCopyRecord(t *testing.T) {
	m := model(t, doc(copyRecord))
	src := copyRecordSrc()
	want := slices.Clone(src)
	want[36] = 1 // The empty string gets pointer 1.
	dst := lazetest.Arena()
	if off := lazetest.Must(lazetest.Copy(dst, laze.Value{Type: lookup(t, m, "rec"), View: view(src, 8)})).View.Offset; off != 8 || !bytes.Equal(dst.Bytes(), want) {
		t.Errorf("copy to %d: %x", off, dst.Bytes())
	}
}

func TestCopyPrefilled(t *testing.T) {
	m := model(t, doc(copyRecord))
	a, _ := lazetest.FieldOf(lookup(t, m, "rec"), "a")
	dst := lazetest.Arena()
	lazetest.Must(dst.New(1, 1))
	// The string at 8 is "hi", with its region at 12 and its bytes at 20.
	off := lazetest.Must(lazetest.Copy(dst, laze.Value{Type: typeAt(m, a.Type()), View: view(copyRecordSrc(), 8)})).View.Offset
	if want := append(words(0, 0, 0, 20, 2), "hi"...); off != 12 || !bytes.Equal(dst.Bytes()[12:], want[12:]) || len(dst.Bytes()) != 22 {
		t.Errorf("copy to %d: %x", off, dst.Bytes())
	}
}

func TestCopyEmptyList(t *testing.T) {
	m := model(t, doc(`"l":{"$type":"list","of":"u64"}`))
	dst := lazetest.Arena()
	if off := lazetest.Must(lazetest.Copy(dst, laze.Value{Type: lookup(t, m, "l"), View: view(make([]byte, 16), 8)})).View.Offset; off != 8 || binary.LittleEndian.Uint32(dst.Bytes()[8:]) != 8 {
		t.Errorf("copy to %d: %x", off, dst.Bytes())
	}
}

func TestCopyOption(t *testing.T) {
	m := model(t, doc(`"opt":{"$type":"option","of":"string"}`))
	opt := lookup(t, m, "opt")
	if n := meta.NodeOf(opt); n.Size() != 12 || n.Align() != 4 {
		t.Fatalf("opt: size %d, align %d", n.Size(), n.Align())
	}
	some := append(words(0, 0, 1, 20, 2), "hi"...)
	for _, src := range [][]byte{some, make([]byte, 20)} {
		dst := lazetest.Arena()
		if off := lazetest.Must(lazetest.Copy(dst, laze.Value{Type: opt, View: view(src, 8)})).View.Offset; off != 8 || !bytes.Equal(dst.Bytes(), src) {
			t.Errorf("copy to %d: %x, want %x", off, dst.Bytes(), src)
		}
	}
}

// TestCopyZeroesUnused copies values whose padding and unused payload bytes are not 0. The copies
// have them 0, as decoding writes them.
func TestCopyZeroesUnused(t *testing.T) {
	m := model(t, doc(`"rec":{"$type":"record","a":"u8","b":"u32","c":"u8"},`+
		`"opt":{"$type":"option","of":"u64"},`+
		`"var":{"$type":"variant","x":"u8","y":"u64","z":null}`))
	for _, c := range []struct {
		ty        string
		src, want []byte
	}{
		{"rec", []byte{0, 0, 0, 0, 0, 0, 0, 0, 7, 0xaa, 0xaa, 0xaa, 1, 0, 0, 0, 2, 0xbb, 0xbb, 0xbb},
			[]byte{0, 0, 0, 0, 0, 0, 0, 0, 7, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}},
		{"opt", append(make([]byte, 8), 0, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 1, 2, 3, 4, 5, 6, 7, 8),
			make([]byte, 24)},
		{"var", append(make([]byte, 8), 0, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 9, 0xdd, 0xdd, 0xdd, 0xdd, 0xdd, 0xdd, 0xdd),
			append(make([]byte, 8), 0, 0, 0, 0, 0, 0, 0, 0, 9, 0, 0, 0, 0, 0, 0, 0)},
		{"var", append(make([]byte, 8), 2, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 0xcc, 9, 9, 9, 9, 9, 9, 9, 9),
			append(make([]byte, 8), 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)},
	} {
		v := laze.Value{Type: lookup(t, m, c.ty), View: view(c.src, 8)}
		if err := laze.Validate(lazetest.Arena(), v); err != nil {
			t.Fatalf("%s: %v", c.ty, err)
		}
		dst := lazetest.Arena()
		if lazetest.Must(lazetest.Copy(dst, v)); !bytes.Equal(dst.Bytes(), c.want) {
			t.Errorf("%s: copy %x, want %x", c.ty, dst.Bytes(), c.want)
		}
	}
}

// link = option<box<link>>, 100000 links long, is one level. Neither validate nor copy recurses per
// pointer.
func TestCopyDeepLinkedList(t *testing.T) {
	m := model(t, doc(`"link":{"$type":"option","of":{"$type":"box","of":"link"}}`))
	ty := lookup(t, m, "link")
	const n = 100_000
	ws := []uint32{0, 0}
	for i := range uint32(n) {
		ws = append(ws, 1, 8+(i+1)*8)
	}
	src := words(append(ws, 0, 0)...)
	if err := laze.Validate(lazetest.Arena(), laze.Value{Type: ty, View: view(src, 8)}); err != nil {
		t.Fatal(err)
	}
	dst := lazetest.Arena()
	if off := lazetest.Must(lazetest.Copy(dst, laze.Value{Type: ty, View: view(src, 8)})).View.Offset; off != 8 || !bytes.Equal(dst.Bytes(), src) {
		t.Errorf("copy to %d differs", off)
	}
}

func TestCopyOptionBox(t *testing.T) {
	m := model(t, doc(`"node":{"$type":"record","v":"string","next":{"$type":"option","of":{"$type":"box","of":"node"}}}`))
	ty := lookup(t, m, "node")
	// node{v: "a", next: node{v: "", next: none}}, the string last in src.
	src := append(words(0, 0, 40, 1, 1, 24, 0, 0, 0, 0), 'a')
	dst := lazetest.Arena()
	want := append(words(0, 0, 24, 1, 1, 28), 'a', 0, 0, 0)
	want = append(want, words(1, 0, 0, 0)...)
	if off := lazetest.Must(lazetest.Copy(dst, laze.Value{Type: ty, View: view(src, 8)})).View.Offset; off != 8 || !bytes.Equal(dst.Bytes(), want) {
		t.Errorf("copy to %d: %x, want %x", off, dst.Bytes(), want)
	}
}

const richTypes = `"rich":{"$type":"record",
        "m":{"$type":"map","key":"string","value":"u32"},
        "fx":{"$type":"list","of":"string","len":2},
        "o":{"$type":"option","of":"string"},
        "r":{"$type":"result","ok":"string","error":"u8"},
        "tu":{"$type":"tuple","items":["u8","string"]}}`

// richValue builds a rich with a distinct string behind every pointer shape, and returns it, and
// the view of each string's slot in a rich.
func richValue(t testing.TB, m *laze.Linked) (laze.View, map[string]func(laze.View) laze.View) {
	t.Helper()
	rich := node(t, m, "rich")
	at := func(name string) (uint32, laze.Type) {
		f, ok := lazetest.FieldOf(lookup(t, m, "rich"), name)
		if !ok {
			t.Fatalf("no field %q", name)
		}
		return f.Offset(), typeAt(m, f.Type())
	}
	// The payload of an option or a result starts at its align.
	payload := func(t laze.Type) uint32 { return uint32(meta.NodeOf(t).Align()) }
	mo, mt := at("m")
	fo, _ := at("fx")
	oo, ot := at("o")
	ro, rt := at("r")
	to, tt := at("tu")
	a := lazetest.Arena()
	root := lazetest.Must(a.New(rich.Size(), uint32(rich.Align())))
	entry := meta.NodeOf(mt.Elem())
	tuple, _ := meta.NodeOf(tt).Shape().Record()
	root.PutList(mo, lazetest.Must(a.NewList(1, entry.Size(), uint32(entry.Align()))))
	strs := map[string]func(laze.View) laze.View{
		"map key": func(v laze.View) laze.View { return v.List(mo).Index(0, entry.Size()) },
		"fixed0":  func(v laze.View) laze.View { return v.At(fo) },
		"fixed1":  func(v laze.View) laze.View { return v.At(fo + 8) },
		"option":  func(v laze.View) laze.View { return v.At(oo + payload(ot)) },
		"result":  func(v laze.View) laze.View { return v.At(ro + payload(rt)) },
		"tuple":   func(v laze.View) laze.View { return v.At(to + tuple.Fields().At(1).Offset()) },
	}
	root.At(oo).PutU8(0, 1)
	for name, s := range strs {
		s(root).PutStr(0, lazetest.Must(a.NewString(name)))
	}
	return root, strs
}

func TestCopyPointerShapes(t *testing.T) {
	m := model(t, doc(richTypes))
	ty := lookup(t, m, "rich")
	src, strs := richValue(t, m)
	if err := laze.Validate(lazetest.Arena(), laze.Value{Type: ty, View: src}); err != nil {
		t.Fatal(err)
	}
	dst := lazetest.Arena()
	lazetest.Must(dst.New(100, 1))
	moved := lazetest.Must(lazetest.Copy(dst, laze.Value{Type: ty, View: src}))
	if err := laze.Validate(lazetest.Arena(), moved); err != nil {
		t.Fatalf("copy is invalid: %v", err)
	}
	clear(src.Arena.Bytes())
	for name, s := range strs {
		if got := s(moved.View).Str(0).String(); got != name {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

// A copy that has no room for all that v points to writes nothing to the values before it, and adds none.
func TestCopyFull(t *testing.T) {
	m := model(t, doc(`"b":{"$type":"box","of":{"$type":"option","of":"string"}},"r":{"$type":"record","b":"b"}`))
	v := lazetest.Must(lazejson.Unmarshal(lazetest.Arena(), lookup(t, m, "r"), strings.NewReader(`{"b":"text"}`)))
	const before = "0123456789abcdef"
	for size := laze.Reserved + len(before); ; size++ {
		a := laze.NewArena(make([]byte, size), 0)
		s := lazetest.Must(a.NewString(before))
		to, whole := v.Type.New(a)
		n := a.Len()
		if whole == nil {
			whole = laze.CopyAt(to, v)
		}
		if whole != nil && a.Len() != n {
			t.Fatalf("in %d bytes: %d bytes stay of a copy that failed", size, a.Len()-n)
		}
		a.Truncate(s.Offset() + s.Len())
		n = a.Len()
		x, box := lookup(t, m, "b").Copy(a, v.View.Deref().Arg())
		if box != nil && a.Len() != n {
			t.Fatalf("in %d bytes: %d bytes stay of a box that failed", size, a.Len()-n)
		}
		if s.String() != before || box == nil && x.View().Str(4).String() != "text" {
			t.Fatalf("in %d bytes: %v and %v, after %q", size, whole, box, s)
		}
		if whole == nil && box == nil {
			return
		}
		if whole != nil && whole != laze.ErrTooLarge || box != nil && box != laze.ErrTooLarge {
			t.Fatalf("in %d bytes: %v and %v", size, whole, box)
		}
	}
}
