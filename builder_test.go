package laze

import (
	"slices"
	"testing"

	"laze.build/laze/internal/arena"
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
		a := new(Arena)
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
		if a.in().TopLen() != 0 {
			t.Errorf("n=%d: top %d after Finish", n, a.in().TopLen())
		}
	}
}

func TestBuilderOrder(t *testing.T) {
	a := new(Arena)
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
		"alignment not a power of two": func() { a.Build(4, 3) },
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
// element, while the arena grows from 16 bytes and moves the top.
func TestBuilderNested(t *testing.T) {
	a := MakeArena(make([]byte, 0, 16), MaxSize)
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

// Discard drops the staged elements, and those of the builders started after it, and does nothing
// once its builder has ended.
func TestBuilderDiscard(t *testing.T) {
	a := new(Arena)
	p := a.Build(4, 4)
	must(p.Append()).PutU32(0, 5)
	c := a.Build(4, 4)
	c.Append()
	d := a.Build(4, 4)
	d.Append()
	c.Discard()
	must(p.Append()).PutU32(0, 6)
	c.Discard()
	l := must(p.Finish())
	p.Discard()
	if !slices.Equal(u32s(l), []uint32{5, 6}) || a.in().TopLen() != 0 {
		t.Errorf("parent of a discarded builder: %v, top %d", u32s(l), a.in().TopLen())
	}
	if panicValue(func() { c.Append() }) == nil {
		t.Error("Append after Discard didn't panic")
	}
	before := slices.Clone(a.Bytes())
	q := a.Build(8, 4)
	q.Append()
	q.Discard()
	if !slices.Equal(a.Bytes(), before) || a.in().TopLen() != 0 {
		t.Errorf("a discarded builder changed the values, or left a top of %d", a.in().TopLen())
	}
	r := a.Build(8, 4)
	r.Append()
	a.Reset()
	r.Discard()
}

// A builder neither finished nor discarded keeps its elements staged, which stops the one it is
// nested in.
func TestBuilderDropped(t *testing.T) {
	a := new(Arena)
	p := a.Build(8, 4)
	p.Append()
	c := a.Build(4, 4)
	c.Append()
	if panicValue(func() { p.Append() }) == nil {
		t.Error("parent of a dropped builder didn't panic")
	}
	p.Discard()
	if a.in().TopLen() != 0 {
		t.Errorf("top %d after the parent's Discard", a.in().TopLen())
	}
}

// An Append that takes the elements to 2^28 bytes fails and stages nothing.
func TestBuilderTooLarge(t *testing.T) {
	a := new(Arena)
	b := a.Build(1<<27, 4)
	must(b.Append()).PutU32(0, 1)
	if _, err := b.Append(); err != ErrTooLarge || b.n != 1 {
		t.Errorf("n %d, err %v", b.n, err)
	}
	l := must(b.Finish())
	if l.Len() != 1 || l.Index(0, 1<<27).U32(0) != 1 {
		t.Errorf("%d elements", l.Len())
	}
}

func TestBuilderFull(t *testing.T) {
	a := MakeArena(make([]byte, 0, 64), 64)
	must(a.New(8, 4))
	b := a.Build(8, 4)
	for b.n < 6 {
		must(b.Append()).PutU32(0, b.n)
	}
	if _, err := b.Append(); err != ErrTooLarge || b.n != 6 {
		t.Fatalf("Append past the max: n %d, err %v", b.n, err)
	}
	if _, err := b.Finish(); err != ErrTooLarge || a.in().TopLen() != 0 || a.Len() != 16 {
		t.Errorf("Finish with no room: err %v, top %d, len %d", err, a.in().TopLen(), a.Len())
	}
	raw := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	s := (*Arena)(arena.Static(raw, len(raw)))
	sb := s.Build(4, 4)
	if _, err := sb.Append(); err != ErrTooLarge {
		t.Error("Append on a static arena didn't fail")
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
	a := new(Arena)
	for _, c := range []struct{ in, want []uint32 }{
		{nil, nil},
		{[]uint32{1, 10, 2, 20}, []uint32{1, 10, 2, 20}},
		{[]uint32{2, 20, 1, 10}, []uint32{1, 10, 2, 20}},
		{[]uint32{1, 10, 1, 11, 0, 5, 1, 12}, []uint32{0, 5, 1, 12}},
	} {
		if got := pairs(keyed(t, a, c.in...)); !slices.Equal(got, c.want) {
			t.Errorf("%v: got %v", c.in, got)
		}
		if a.in().TopLen() != 0 {
			t.Errorf("%v: top %d", c.in, a.in().TopLen())
		}
	}
}

// TestBuilderMapFull fails FinishMap at its word push and at its copy, then finishes once there is
// room.
func TestBuilderMapFull(t *testing.T) {
	for _, room := range []uint32{8 + 16, 8 + 16 + 8} {
		a := MakeArena(make([]byte, 0, room), room)
		b := a.Build(8, 4)
		must(b.Append()).PutU32(0, 2)
		must(b.Append()).PutU32(0, 1)
		if _, err := b.FinishMap(KeyU32); err != ErrTooLarge || a.in().TopLen() != 0 {
			t.Fatalf("room %d: err %v, top %d", room, err, a.in().TopLen())
		}
	}
	for _, c := range []struct {
		room   uint32
		first  uint32
		sorted []uint32
	}{{48, 2, []uint32{1, 0, 2, 0}}, {40, 0, []uint32{0, 0, 1, 0}}} {
		a := MakeArena(make([]byte, 0, c.room), c.room)
		b := a.Build(8, 4)
		must(b.Append()).PutU32(0, c.first)
		must(b.Append()).PutU32(0, 1)
		if got := pairs(must(b.FinishMap(KeyU32))); !slices.Equal(got, c.sorted) {
			t.Errorf("room %d: got %v", c.room, got)
		}
	}
}

func TestBuilderMapKey(t *testing.T) {
	a := new(Arena)
	for _, k := range []Key{0, KeyU64 + 1, KeyString - 1, KeyString + 1} {
		b := a.Build(8, 4)
		if panicValue(func() { b.FinishMap(k) }) == nil {
			t.Errorf("FinishMap(%d) of no entries didn't panic", k)
		}
	}
}

func TestBuilderAllocs(t *testing.T) {
	a := new(Arena)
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
	a := new(Arena)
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
