package lazeguest

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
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
// func point writes the point 1, 2 after other bytes.
type fill struct {
	x    laze.Interface
	size uint32
}

func (f fill) Interface() laze.Interface { return f.x }

func (f fill) Height() uint32 { return 0 }

func (f fill) Call(_ context.Context, member uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
	if member == 1 {
		if _, err := call.Out.NewString("before"); err != nil {
			return 0, err
		}
		v, err := call.Out.New(8, 4)
		if err != nil {
			return 0, err
		}
		v.PutU32(0, 1)
		v.PutU32(4, 2)
		return uint64(v.Offset), nil
	}
	h, err := call.Out.New(8, 4)
	if err != nil {
		return 0, err
	}
	b, err := call.Out.NewList(f.size, 1, 1)
	if err != nil {
		return 0, err
	}
	copy(b.Bytes(), args[0].Bytes)
	h.PutU32(0, b.Offset())
	h.PutU32(4, uint32(len(args[0].Bytes)))
	return uint64(h.Offset), nil
}

// The guest gives a result's text where the implementation wrote it, and a value at laze.Reserved of
// its bytes. It traps when its result arena is full.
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
	Export(fill{probe, 0}, 1, nil)
	r = state.held[1]
	if want := []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}; !bytes.Equal(r.b[r.at-addr(r.b):][:r.n], want) {
		t.Errorf("a point of the bytes %v, want %v", r.b[:r.n], want)
	}
	Realloc(r.at, r.n, 1, 0)
	traps(t, "no room", func() { Export(fill{probe, lazewasm.MaxLen}, 0, []uint64{uint64(p), uint64(len(in))}) })
	Realloc(p, uint32(len(in)), 1, 0)
}
