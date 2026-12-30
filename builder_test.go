package laze

import (
	"slices"
	"testing"
)

func u32s(l List) []uint32 {
	var out []uint32
	for i := range l.Len() {
		out = append(out, l.Index(i, 4).U32(0))
	}
	return out
}

func panicValue(f func()) (p any) {
	defer func() { p = recover() }()
	f()
	return nil
}

func TestBuilderList(t *testing.T) {
	for _, n := range []uint32{0, 1, 1000} {
		a := testArena()
		b := a.Build(4, 4)
		for i := range n {
			must(b.Append()).PutU32(0, i*3)
		}
		l := must(b.Finish())
		if l.Len() != n {
			t.Fatalf("n=%d: got %v", n, u32s(l))
		}
		for i, x := range u32s(l) {
			if x != uint32(i)*3 {
				t.Fatalf("n=%d: got %v", n, u32s(l))
			}
		}
		if n == 0 && l.Offset() != 4 {
			t.Errorf("empty list pointer %d, want 4", l.Offset())
		}
		if a.in().End() != uint32(len(a.in().Buf())) {
			t.Errorf("n=%d: top %d after Finish", n, a.in().End())
		}
	}
}

func TestBuilderOrder(t *testing.T) {
	a := testArena()
	cases := map[string]func(){
		"parent Append with a child open": func() {
			p := a.Build(8, 4)
			p.Append()
			c := a.Build(4, 4)
			c.Append()
			p.Append()
		},
		"parent Finish with a child open": func() {
			p := a.Build(8, 4)
			p.Append()
			c := a.Build(4, 4)
			c.Append()
			p.Finish()
		},
		"Append after Finish": func() {
			p := a.Build(8, 4)
			p.Finish()
			p.Append()
		},
		"zero Builder": func() {
			var p Builder
			p.Append()
		},
		"Reset with elements staged": func() {
			p := a.Build(8, 4)
			p.Append()
			a.Reset()
			p.Finish()
		},
	}
	for name, f := range cases {
		a.Reset()
		if panicValue(f) == nil {
			t.Errorf("%s: no panic", name)
		}
	}
	a.Reset()
	p := a.Build(4, 4)
	must(p.Append()).PutU32(0, 1)
	q := a.Build(4, 4)
	must(q.Append()).PutU32(0, 2)
	l2 := must(q.Finish())
	must(p.Append()).PutU32(0, 3)
	l1 := must(p.Finish())
	if !slices.Equal(u32s(l1), []uint32{1, 3}) || !slices.Equal(u32s(l2), []uint32{2}) {
		t.Errorf("LIFO builders: %v %v", u32s(l1), u32s(l2))
	}
}

// TestBuilderNested builds a list of lists of strings, setting each inner list in a staged
// element.
func TestBuilderNested(t *testing.T) {
	a := testArena()
	b := a.Build(8, 4)
	for i := range 20 {
		e := must(b.Append())
		c := a.Build(8, 4)
		for j := range i % 4 {
			must(c.Append()).PutStr(0, must(a.NewString(string(rune('a'+j)))))
		}
		e.PutList(0, must(c.Finish()))
		if e.List(0).Len() != uint32(i%4) {
			t.Fatalf("inner %d: len %d", i, e.List(0).Len())
		}
	}
	outer := must(b.Finish())
	for i := range uint32(20) {
		got := strs(outer.Index(i, 8).List(0))
		if len(got) != int(i%4) || len(got) > 0 && got[len(got)-1] != string(rune('a'+len(got)-1)) {
			t.Fatalf("inner %d: %q", i, got)
		}
	}
}

// A builder that is not finished keeps its elements staged, which stops the one it is nested in.
func TestBuilderDropped(t *testing.T) {
	a := testArena()
	p := a.Build(8, 4)
	p.Append()
	c := a.Build(4, 4)
	c.Append()
	if panicValue(func() { p.Append() }) == nil {
		t.Error("parent of a dropped builder didn't panic")
	}
}

// keyed stages (key, value) u32 entries in a map builder and finishes it.
func keyed(t *testing.T, a *Arena, kv ...uint32) List {
	b := a.Build(8, 4)
	for i := 0; i < len(kv); i += 2 {
		e := must(b.Append())
		e.PutU32(0, kv[i])
		e.PutU32(4, kv[i+1])
	}
	return must(b.FinishMap(KeyU32))
}

func pairs(m List) []uint32 {
	var out []uint32
	for i := range m.Len() {
		out = append(out, m.Index(i, 8).U32(0), m.Index(i, 8).U32(4))
	}
	return out
}

func TestBuilderMap(t *testing.T) {
	a := testArena()
	for _, c := range []struct{ in, want []uint32 }{
		{nil, nil},
		{[]uint32{1, 10, 2, 20}, []uint32{1, 10, 2, 20}},
		{[]uint32{2, 20, 1, 10}, []uint32{1, 10, 2, 20}},
		{[]uint32{1, 10, 1, 11, 0, 5, 1, 12}, []uint32{0, 5, 1, 12}},
	} {
		if got := pairs(keyed(t, a, c.in...)); !slices.Equal(got, c.want) {
			t.Errorf("%v: got %v", c.in, got)
		}
		if a.in().End() != uint32(len(a.in().Buf())) {
			t.Errorf("%v: top %d", c.in, a.in().End())
		}
	}
}

// Append and Finish fail with no room, and Append then stages nothing.
func TestBuilderFull(t *testing.T) {
	a := NewArena(make([]byte, 64), 0)
	must(a.New(8, 4))
	b := a.Build(8, 4)
	for b.n < 6 {
		must(b.Append()).PutU32(0, b.n)
	}
	if _, err := b.Append(); err != ErrTooLarge || b.n != 6 {
		t.Fatalf("Append past the end: n %d, err %v", b.n, err)
	}
	if _, err := b.Finish(); err != ErrTooLarge || a.in().End() != 64 || a.Len() != 16 {
		t.Errorf("Finish with no room: err %v, end %d, len %d", err, a.in().End(), a.Len())
	}
	s := OpenArena(make([]byte, 8)).Build(4, 4)
	if _, err := s.Append(); err != ErrTooLarge {
		t.Error("Append on a full arena didn't fail")
	}
}

// TestBuilderMapFull fails FinishMap at its word push and at its copy, then finishes once there is
// room.
func TestBuilderMapFull(t *testing.T) {
	for _, room := range []uint32{8 + 16, 8 + 16 + 8} {
		a := NewArena(make([]byte, room), 0)
		b := a.Build(8, 4)
		must(b.Append()).PutU32(0, 2)
		must(b.Append()).PutU32(0, 1)
		if _, err := b.FinishMap(KeyU32); err != ErrTooLarge || a.in().End() != room {
			t.Fatalf("room %d: err %v, end %d", room, err, a.in().End())
		}
	}
	for _, c := range []struct {
		room   uint32
		first  uint32
		sorted []uint32
	}{{48, 2, []uint32{1, 0, 2, 0}}, {40, 0, []uint32{0, 0, 1, 0}}} {
		a := NewArena(make([]byte, c.room), 0)
		b := a.Build(8, 4)
		must(b.Append()).PutU32(0, c.first)
		must(b.Append()).PutU32(0, 1)
		if got := pairs(must(b.FinishMap(KeyU32))); !slices.Equal(got, c.sorted) {
			t.Errorf("room %d: got %v", c.room, got)
		}
	}
}

func TestBuilderMapKey(t *testing.T) {
	a := testArena()
	for _, k := range []Key{0, KeyU64 + 1, KeyString - 1, KeyString + 1} {
		b := a.Build(8, 4)
		if panicValue(func() { b.FinishMap(k) }) == nil {
			t.Errorf("FinishMap(%d) of no entries didn't panic", k)
		}
	}
}

func TestBuilderAllocs(t *testing.T) {
	a := testArena()
	run := func() {
		a.Reset()
		b := a.Build(4, 4)
		for i := range uint32(1000) {
			e, _ := b.Append()
			e.PutU32(0, i)
		}
		b.Finish()
		mb := a.Build(8, 4)
		for i := range uint32(1000) {
			e, _ := mb.Append()
			e.PutU32(0, (i*7919)%1000)
		}
		mb.FinishMap(KeyU32)
	}
	run()
	if n := testing.AllocsPerRun(10, run); n != 0 {
		t.Errorf("%v allocs", n)
	}
}

// BenchmarkList10k builds a 10k-element u32 list by builder, and by NewList then writing each
// element.
func BenchmarkList10k(b *testing.B) {
	a := testArena()
	b.Run("builder", func(b *testing.B) {
		for b.Loop() {
			a.Reset()
			l := a.Build(4, 4)
			for i := range uint32(10000) {
				e, _ := l.Append()
				e.PutU32(0, i)
			}
			l.Finish()
		}
	})
	b.Run("new", func(b *testing.B) {
		for b.Loop() {
			a.Reset()
			l, _ := a.NewList(10000, 4, 4)
			for i := range uint32(10000) {
				l.Index(i, 4).PutU32(0, i)
			}
		}
	})
}
