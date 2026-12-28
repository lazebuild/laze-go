package lazeguest

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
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

// fill is host code of the interface probe, whose func echo writes a result of size bytes, whose func point
// writes the point 1, 2 and a string that it does not hold, and whose func size gives size.
type fill struct {
	x    laze.Interface
	size uint32
}

func (f fill) Interface() laze.Interface { return f.x }

func (f fill) Height() uint32 { return 0 }

func (f fill) Call(_ context.Context, _ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	switch member {
	case 1:
		out.PutU32(0, 1)
		out.PutU32(4, 2)
		_, err := out.Arena.NewString("unused")
		return err
	case 2:
		out.PutU32(0, f.size)
		return nil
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
	pair := Export(fill{probe, 2}, 0, []uint64{uint64(p), uint64(len(in))})
	// The guest holds the argument, then the result, which its pair points to until the host frees it.
	r := &state.held[1]
	Export(fill{x: probe}, 1, nil)
	if at, n := binary.LittleEndian.Uint32(r.pair[:]), binary.LittleEndian.Uint32(r.pair[4:]); n != 2 || at != r.at || string(r.b) != "hi" || uint32(pair) != addr(r.pair[:]) {
		t.Errorf("a result of %q at %d, with the pair %d, %d", r.b, r.at, at, n)
	}
	Realloc(r.at, 2, 1, 0)
	r = &state.held[2]
	if want := []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}; !bytes.Equal(r.b, want) {
		t.Errorf("a point of the bytes %v, want %v", r.b, want)
	}
	Realloc(r.at, uint32(len(r.b)), 1, 0)
	traps(t, "no room", func() { Export(fill{probe, lazewasm.MaxLen}, 0, []uint64{uint64(p), uint64(len(in))}) })
	Realloc(p, uint32(len(in)), 1, 0)
}

// A call of an export allocates nothing, and gives back all that it took of the guest's memory, also while the
// host keeps an argument.
func TestExportAllocs(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","point":{"$type":"record","x":"u32","y":"u32"},"probe":{"$type":"interface","echo":{"$type":"func","params":{"text":"string"},"result":"string"},
		"point":{"$type":"func","result":"point"},"size":{"$type":"func","result":"u32"}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	var impl laze.Implementation = fill{probe, 2}
	p := Realloc(0, 0, 1, 2)
	free, raw := len(state.work.Memory), []uint64{uint64(p), 2}
	if n := testing.AllocsPerRun(100, func() {
		Export(impl, 0, raw)
		Realloc(state.held[1].at, 2, 1, 0)
		Export(impl, 2, nil)
	}); n != 0 || len(state.work.Memory) != free {
		t.Errorf("%v allocations, and %d of %d bytes free", n, len(state.work.Memory), free)
	}
	if Realloc(p, 2, 1, 0); len(state.work.Memory) != len(state.memory) {
		t.Errorf("%d of %d bytes free", len(state.work.Memory), len(state.memory))
	}
}

// A result that the host keeps takes only its own bytes, also if the guest left more beside it.
func TestKeptResults(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","point":{"$type":"record","x":"u32","y":"u32"},"probe":{"$type":"interface","echo":{"$type":"func","params":{"text":"string"},"result":"string"},"point":{"$type":"func","result":"point"}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	free := len(state.work.Memory)
	for range MaxBuffers {
		Export(fill{x: probe}, 1, nil)
	}
	if left := len(state.work.Memory); left != free-16*MaxBuffers {
		t.Errorf("%d points take %d bytes", MaxBuffers, free-left)
	}
	for i := range state.held {
		h := &state.held[i]
		if want := []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}; !bytes.Equal(h.b, want) {
			t.Errorf("point %d is %v", i, h.b)
		}
		Realloc(h.at, 16, 1, 0)
	}
}

// An integer passes extended to 32 bits. After a refusal an import runs nothing.
func TestImportScalars(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","probe":{"$type":"interface","f":{"$type":"func","params":{"a":"u8","b":"s8","c":"s16"},"result":"u32"}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	var got []uint64
	imported := NewImport(probe, func(raw []uint64) uint64 { got = append(got, raw...); return 5 })
	ty, _ := probe.MemberType(0)
	out := lazetest.Must(ty.New(new(laze.Arena)))
	args := []laze.Arg{{Bits: 0x1ff}, {Bits: 0xff}, {Bits: 0xfffe}}
	call := func() error {
		return laze.Call(context.Background(), imported, new(laze.Work), 0, args, out)
	}
	if err := call(); err != nil || out.U32(0) != 5 || !slices.Equal(got, []uint64{0xff, 0xffffffff, 0xfffffffe}) {
		t.Errorf("%d, %v, and the host got %#x", out.U32(0), err, got)
	}
	state.refused = true
	defer func() { state.refused = false }()
	if err := call(); err != errRefused || len(got) != 3 {
		t.Errorf("after a refusal: %v, and the host got %d params", err, len(got))
	}
}

// An import takes a sink that the host opened for the export, also through the sinks of the code between.
func TestForwardedSinks(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","point":{"$type":"record","x":"u32"},"probe":{"$type":"interface",
		"values":{"$type":"func","params":{"to":{"$type":"sink","of":"point"}}},"bytes":{"$type":"func","params":{"to":{"$type":"sink","of":"u8"}}}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	var got []uint64
	f := func(raw []uint64) uint64 { got = append(got, raw...); return 0 }
	imported := NewImport(probe, f, f)
	p := &port{fd: 7}
	values, bytes := laze.Sink{Values: p}, laze.MakeSink(p)
	for i, a := range []laze.Arg{{Kind: laze.ArgValues, Sink: laze.Sink{Values: &values}}, {Kind: laze.ArgSink, Sink: laze.MakeSink(&bytes)}} {
		if err := laze.Call(context.Background(), imported, new(laze.Work), uint32(i), []laze.Arg{a}, laze.View{}); err != nil || len(got) != i+1 || got[i] != 7 {
			t.Errorf("%s: %v, and the host got %v", probe.MemberName(uint32(i)), err, got)
		}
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
