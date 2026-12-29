package lazeguest

import (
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

// fill is host code of the interface probe whose func echo writes a result of size bytes.
type fill struct {
	x    laze.Interface
	size uint32
}

func (f fill) Interface() laze.Interface { return f.x }

func (f fill) Height() uint32 { return 0 }

func (f fill) Call(_ context.Context, _ uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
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
	return 0, nil
}

// The guest gives a result's text where the implementation wrote it, and traps when its result
// arena is full.
func TestExport(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","probe":{"$type":"interface","echo":{"$type":"func","params":{"text":"string"},"result":"string"}}}`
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
	traps(t, "no room", func() { Export(fill{probe, lazewasm.MaxLen}, 0, []uint64{uint64(p), uint64(len(in))}) })
	Realloc(p, uint32(len(in)), 1, 0)
}

// rename is host code of a func whose result is a person, which it names twice. After a refusal it
// writes no person.
type rename struct {
	x       laze.Interface
	refused bool
}

func (r rename) Interface() laze.Interface { return r.x }

func (r rename) Height() uint32 { return 0 }

func (r rename) Call(_ context.Context, _ uint32, _ []laze.Arg, call *laze.Call) (uint64, error) {
	if state.refused = r.refused; r.refused {
		return 0, nil
	}
	v := lazetest.Must(call.Out.New(8, 4))
	for _, name := range []string{"secret", "Ada"} {
		v.PutStr(0, lazetest.Must(call.Out.NewString(name)))
	}
	return 0, nil
}

// The guest gives a value without what else the implementation left in the arena, and an empty result
// after a refusal, as the host discards it.
func TestExportValue(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","person":{"$type":"record","name":"string"},"probe":{"$type":"interface","f":{"$type":"func","result":"person"}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	for refused, want := range map[bool]string{false: "\x00\x00\x00\x00\x00\x00\x00\x00\x10\x00\x00\x00\x03\x00\x00\x00Ada", true: ""} {
		Export(rename{probe, refused}, 0, nil)
		r := state.held[0]
		if got := string(r.b[r.at-addr(r.b):][:r.n]); got != want {
			t.Errorf("refused %v: a result of the bytes %q, want %q", refused, got, want)
		}
		Realloc(r.at, r.n, 1, 0)
	}
}
