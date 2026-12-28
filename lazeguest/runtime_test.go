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

func TestRealloc(t *testing.T) {
	traps(t, "only allocates and frees", func() { Realloc(1, 0, 1, 4) })
	traps(t, "alignment", func() { Realloc(0, 0, 4, 4) })
	traps(t, "2^28", func() { Realloc(0, 0, 1, lazewasm.MaxLen) })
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
// func point writes the point 1, 2 after a string of size bytes and before another string.
type fill struct {
	x    laze.Interface
	size uint32
}

func (f fill) Interface() laze.Interface { return f.x }

func (f fill) Height() uint32 { return 0 }

func (f fill) Call(_ context.Context, a *laze.Arena, member uint32, args []laze.Arg, _ laze.CallOptions) (uint64, error) {
	if member == 1 {
		if _, err := a.NewString(strings.Repeat("x", int(f.size))); err != nil {
			return 0, err
		}
		v, err := a.New(8, 4)
		if err != nil {
			return 0, err
		}
		v.PutU32(0, 1)
		v.PutU32(4, 2)
		_, err = a.NewString("after")
		return uint64(v.Offset), err
	}
	h, err := a.New(8, 4)
	if err != nil {
		return 0, err
	}
	b, err := a.NewList(f.size, 1, 1)
	if err != nil {
		return 0, err
	}
	copy(b.Bytes(), args[0].Bytes)
	h.PutU32(0, b.Offset())
	h.PutU32(4, uint32(len(args[0].Bytes)))
	return uint64(h.Offset), nil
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
	// The guest holds the argument, then the result, whose pair ends its bytes.
	r := state.held[1]
	pair := r.b[len(r.b)-8:]
	if at := binary.LittleEndian.Uint32(pair); r.n != 2 || at != r.at || string(r.b[at-addr(r.b):][:2]) != "hi" {
		t.Errorf("a result of %d bytes at %d, with the pair %v", r.n, r.at, pair)
	}
	Realloc(r.at, r.n, 1, 0)
	for _, before := range []uint32{0, 6} {
		Export(fill{probe, before}, 1, nil)
		r = state.held[1]
		if want := []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}; !bytes.Equal(r.b[:r.n], want) {
			t.Errorf("a point of the bytes %v, want %v", r.b[:r.n], want)
		}
		Realloc(r.at, r.n, 1, 0)
	}
	traps(t, "no room", func() { Export(fill{probe, lazewasm.MaxLen}, 0, []uint64{uint64(p), uint64(len(in))}) })
	Realloc(p, uint32(len(in)), 1, 0)
}

// broken is host code of the interface probe that leaves the box of its result unset, after the host
// refused a sink if refused is true.
type broken struct {
	fill
	refused bool
}

func (b broken) Call(_ context.Context, a *laze.Arena, _ uint32, _ []laze.Arg, _ laze.CallOptions) (uint64, error) {
	state.refused = b.refused
	v, err := a.New(4, 4)
	return uint64(v.Offset), err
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
	if r.n != 0 {
		t.Errorf("a result of %d bytes after a refusal", r.n)
	}
	Realloc(r.at, r.n, 1, 0)
	state.refused = false
}

// An Import passes the address of an argument that is in the call's arena, which validating the next
// argument must not move.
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
			t.Error("an argument moved after it was lowered")
		}
		return 0
	})
	if _, err := laze.Call(context.Background(), f, &a, 0, args, laze.CallOptions{}); err != nil || !called {
		t.Errorf("called %v, %v", called, err)
	}
}
