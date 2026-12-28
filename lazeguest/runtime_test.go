package lazeguest

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazewasm"
)

// traps reports whether f panics, as a trap of the guest, with a message that has want.
func traps(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		r := recover()
		if s, _ := r.(string); !strings.Contains(s, want) {
			t.Errorf("panic %v, want %q", r, want)
		}
	}()
	f()
}

func init() { Start(make([]byte, 1<<20)) }

func TestRealloc(t *testing.T) {
	traps(t, "only allocates and frees", func() { Realloc(1, 0, 1, 4) })
	traps(t, "alignment", func() { Realloc(0, 0, 4, 4) })
	traps(t, "no room", func() { Realloc(0, 0, 1, 1<<20) })
	var at [MaxBuffers]uint32
	for i := range at {
		at[i] = Realloc(0, 0, 1, uint32(i))
	}
	traps(t, "more regions", func() { Realloc(0, 0, 1, 1) })
	traps(t, "not the region's", func() { Realloc(at[3], 4, 1, 0) })
	for i, p := range at {
		if r := Realloc(p, uint32(i), 1, 0); r != 0 {
			t.Errorf("freeing region %d gives %d", i, r)
		}
	}
	traps(t, "no region", func() { Realloc(at[0], 0, 1, 0) })
}

// fill is host code of the interface probe, whose func echo writes a result of size bytes, and whose
// func point writes the point 1, 2 and a string that it does not hold.
type fill struct {
	x    laze.Interface
	size uint32
}

func (f fill) Interface() laze.Interface { return f.x }

func (f fill) Height() uint32 { return 0 }

func (f fill) Call(_ context.Context, _ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	if member == 1 {
		out.PutU32(0, 1)
		out.PutU32(4, 2)
		_, err := out.Arena.NewString("unused")
		return err
	}
	b, err := out.Arena.NewList(f.size, 1, 1)
	if err != nil {
		return err
	}
	copy(b.Bytes(), args[0].Bytes)
	out.PutU32(0, b.Offset())
	out.PutU32(4, uint32(len(args[0].Bytes)))
	return nil
}

// The guest gives a result's text, and a value at laze.Reserved of bytes that hold nothing else. It
// traps when its result arena is full.
func TestExport(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","point":{"$type":"record","x":"u32","y":"u32"},"probe":{"$type":"interface","echo":{"$type":"func","params":{"text":"string"},"result":"string"},"point":{"$type":"func","result":"point"}}}`
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := l.Interface("probe")
	in := []byte("hi")
	p := Realloc(0, 0, 1, uint32(len(in)))
	copy(find(p, 2).b, in)
	Export(fill{probe, 2}, 0, []uint64{uint64(p), uint64(len(in))})
	// The guest holds the argument, then the result, which the pair points to.
	r := state.held[1]
	if at, n := binary.LittleEndian.Uint32(state.pair[:]), binary.LittleEndian.Uint32(state.pair[4:]); n != 2 || at != r.at || string(r.b) != "hi" {
		t.Errorf("a result of %q at %d, with the pair %d, %d", r.b, r.at, at, n)
	}
	Realloc(r.at, 2, 1, 0)
	Export(fill{x: probe}, 1, nil)
	r = state.held[1]
	if want := []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}; !bytes.Equal(r.b, want) {
		t.Errorf("a point of the bytes %v, want %v", r.b, want)
	}
	Realloc(r.at, uint32(len(r.b)), 1, 0)
	traps(t, "no room", func() { Export(fill{probe, lazewasm.MaxLen}, 0, []uint64{uint64(p), uint64(len(in))}) })
	Realloc(p, uint32(len(in)), 1, 0)
}

// A call of an export allocates nothing, and leaves all of the guest's memory free.
func TestExportAllocs(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","probe":{"$type":"interface","echo":{"$type":"func","params":{"text":"string"},"result":"string"}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	var impl laze.Implementation = fill{probe, 2}
	raw := make([]uint64, 2)
	if n := testing.AllocsPerRun(10, func() {
		p := Realloc(0, 0, 1, 2)
		copy(find(p, 2).b, "hi")
		raw[0], raw[1] = uint64(p), 2
		Export(impl, 0, raw)
		Realloc(p, 2, 1, 0)
		Realloc(binary.LittleEndian.Uint32(state.pair[:]), 2, 1, 0)
	}); n != 0 || len(state.work.Memory) != len(state.memory) {
		t.Errorf("%v allocations, and %d of %d bytes free", n, len(state.work.Memory), len(state.memory))
	}
}

// broken is host code of the interface probe that leaves the box of its result unset, after the host
// refused a sink if refused is true.
type broken struct {
	fill
	refused bool
}

func (b broken) Call(context.Context, *laze.Work, uint32, []laze.Arg, laze.View) error {
	state.refused = b.refused
	return nil
}

// A result that is not valid traps, but not after a refusal, when the host discards the result.
func TestExportInvalidResult(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","node":{"$type":"record","next":{"$type":"box","of":"u32"}},"probe":{"$type":"interface","f":{"$type":"func","result":"node"}}}`
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := l.Interface("probe")
	traps(t, "the result is not valid: null_box", func() { Export(broken{fill{x: probe}, false}, 0, nil) })
	Export(broken{fill{x: probe}, true}, 0, nil)
	r := state.held[0]
	if len(r.b) != 0 {
		t.Errorf("a result of %d bytes after a refusal", len(r.b))
	}
	Realloc(r.at, 0, 1, 0)
	state.refused = false
}

// An Import passes the address of a contained argument, not of a copy.
func TestImportArgumentStays(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","names":{"$type":"list","of":"string"},"probe":{"$type":"interface","f":{"$type":"func","params":{"x":"names","y":"names"}}}}`
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := l.Interface("probe")
	names, _ := l.Lookup("names")
	list := func(a *laze.Arena, n int) laze.Arg {
		v, err := new(lazejson.Codec).Unmarshal(names, []byte(`["a"`+strings.Repeat(`,"b"`, n-1)+`]`), a)
		if err != nil {
			t.Fatal(err)
		}
		return laze.Arg{Kind: laze.ArgList, List: v.View.List(0)}
	}
	var a, b laze.Arena
	args := []laze.Arg{list(&a, 1), list(&b, 10_000)}
	called := false
	f := NewImport(probe, func(raw []uint64) uint64 {
		called = true
		if uint32(raw[0]) != addr(a.Bytes()) || uint32(raw[2]) != addr(b.Bytes()) {
			t.Error("an argument is a copy")
		}
		return 0
	})
	if err := laze.Call(context.Background(), f, &laze.Work{Memory: make([]byte, 1<<20)}, 0, args, laze.View{}); err != nil || !called {
		t.Errorf("called %v, %v", called, err)
	}
}
