package laze_test

import (
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
)

func doc(decls string) string {
	return `{"$schema":"laze:schema","$package":"example:test",` + decls + `}`
}

// model builds the schema document d, which uses no other.
func model(t testing.TB, d string) *laze.Linked {
	t.Helper()
	l, err := lazetest.Build(d, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func lookup(t testing.TB, l *laze.Linked, name string) laze.Type {
	t.Helper()
	ty, ok := l.Lookup(name)
	if !ok {
		t.Fatalf("no type %q", name)
	}
	return ty
}

func node(t testing.TB, l *laze.Linked, name string) layout.Node {
	t.Helper()
	return meta.NodeOf(lookup(t, l, name))
}

// typeAt returns type i of l.
func typeAt(l *laze.Linked, i uint32) laze.Type { return laze.Type{Linked: l, Index: i} }

// view returns the view at off of an arena over b, or of an empty one if b is shorter than
// laze.Reserved, which validates the same, as out_of_bounds at 0.
func view(b []byte, off uint32) laze.View {
	if len(b) < laze.Reserved {
		b = nil
	}
	a := laze.MakeArena(b, laze.MaxSize)
	return laze.View{Arena: &a, Offset: off}
}

func TestKinds(t *testing.T) {
	if len(laze.Kinds) != int(layout.NodeKindRule)+1 {
		t.Fatalf("%d kinds, want %d", len(laze.Kinds), layout.NodeKindRule+1)
	}
	for i, k := range laze.Kinds {
		if layout.NodeKind(k) != layout.NodeKind(i) {
			t.Errorf("kind %s is %d", layout.NodeKind(i), k)
		}
		if i < int(layout.NodeKindRule) && meta.Kind(i).String() != layout.NodeKind(i).String() {
			t.Errorf("kind %d: %s, node kind %s", i, meta.Kind(i), layout.NodeKind(i))
		}
	}
}
