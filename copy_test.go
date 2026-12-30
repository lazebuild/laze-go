package laze_test

import (
	"bytes"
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

// CopyAt writes into a slot allocated before the copy's regions, in another arena and in the
// source's own.
func TestCopyAt(t *testing.T) {
	a := lazetest.Arena()
	n := bookLayout(a)
	for _, dst := range []*laze.Arena{lazetest.Arena(), a} {
		slot := lazetest.Must(layout.NewLayout(dst))
		if err := laze.CopyAt(slot, n); err != nil {
			t.Fatal(err)
		}
		checkBook(t, n)
		checkBook(t, slot)
		if err := laze.Validate(lazetest.Arena(), slot); err != nil {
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
		if err := laze.CopyAt(from.WRAP(out), from); err != nil {
			t.Fatal(err)
		}
		same("after "+before, out)
	}
	n := meta.NodeOf(from.Type)
	dst := lazetest.Arena()
	b := dst.Build(n.Size(), uint32(n.Align()))
	for range 3 {
		if err := laze.CopyAt(from.WRAP(lazetest.Must(b.Append())), from); err != nil {
			t.Fatal(err)
		}
	}
	list := lazetest.Must(b.Finish())
	for i := range list.Len() {
		same("a staged element", list.Index(i, n.Size()))
	}

	if n := testing.AllocsPerRun(10, func() {
		dst.Reset()
		if err := laze.CopyAt(from.WRAP(lazetest.Must(from.Type.New(dst))), from); err != nil {
			t.Error(err)
		}
	}); n != 0 {
		t.Errorf("a warm copy allocates %v times", n)
	}
	for size := laze.Reserved + n.Size(); size < a.Len(); size++ {
		out := lazetest.Must(from.Type.New(laze.NewArena(make([]byte, size), 0)))
		if err := laze.CopyAt(from.WRAP(out), from); err != laze.ErrTooLarge {
			t.Fatalf("in %d bytes: %v", size, err)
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

// A copy that has no room for all that v points to writes nothing to the values before it, and adds none.
func TestCopyFull(t *testing.T) {
	m := model(t, doc(`"b":{"$type":"box","of":{"$type":"option","of":"string"}},"r":{"$type":"record","b":"b"}`))
	v := lazetest.Must(lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: lookup(t, m, "r")}, strings.NewReader(`{"b":"text"}`)))
	const before = "0123456789abcdef"
	for size := laze.Reserved + len(before); ; size++ {
		a := laze.NewArena(make([]byte, size), 0)
		s := lazetest.Must(a.NewString(before))
		to, whole := v.Type.New(a)
		n := a.Len()
		if whole == nil {
			whole = laze.CopyAt(v.WRAP(to), v)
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

const richTypes = `"rich":{"$type":"record",
        "m":{"$type":"map","key":"string","value":"u32"},
        "fx":{"$type":"list","of":"string","len":2},
        "o":{"$type":"option","of":"string"},
        "r":{"$type":"result","ok":"string","error":"u8"},
        "tu":{"$type":"tuple","items":["u8","string"]}}`

// richValue returns a rich with a string behind every shape of pointer.
func richValue(m *laze.Linked) laze.Value {
	t, _ := m.Lookup("rich")
	return lazetest.Must(lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: t},
		strings.NewReader(`{"m":{"key":1},"fx":["fixed0","fixed1"],"o":"option","r":{"ok":"result"},"tu":[1,"tuple"]}`)))
}
