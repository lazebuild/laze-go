package lazeguest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/abi"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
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

func init() { Start(make([]byte, 1<<20), 1<<20) }

func TestRealloc(t *testing.T) {
	traps(t, "only allocates and frees", func() { Realloc(1, 0, 1, 4) })
	traps(t, "alignment", func() { Realloc(0, 0, 4, 4) })
	for _, n := range []uint32{1<<20 + 1, math.MaxUint32} {
		if p := Realloc(0, 0, 1, n); p != 0 {
			t.Errorf("a buffer of %d bytes with no room at %d", n, p)
		}
	}
	var at [MaxBuffers]uint32
	for i := range at {
		if at[i] = Realloc(0, 0, 1, uint32(i)); at[i] == 0 || slices.Contains(at[:i], at[i]) {
			t.Errorf("buffer %d is at %d", i, at[i])
		}
	}
	if p := Realloc(0, 0, 1, 1); p != 0 {
		t.Errorf("one more than MaxBuffers at %d", p)
	}
	traps(t, "not the region's", func() { Realloc(at[3], 4, 1, 0) })
	for i, p := range at {
		if r := Realloc(p, uint32(i), 1, 0); r != 0 {
			t.Errorf("freeing region %d gives %d", i, r)
		}
	}
	traps(t, "no region", func() { Realloc(at[0], 0, 1, 0) })
}

// probe is an interface with a func for each way that a result crosses.
var probe = lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:abi","point":{"$type":"record","x":"u32","y":"u32"},"probe":{"$type":"interface",
	"echo":{"$type":"func","params":{"text":"string"},"result":"string"},"point":{"$type":"func","result":"point"},"size":{"$type":"func","result":"u32"},
	"points":{"$type":"func","result":{"$type":"list","of":"point"}},"boxed":{"$type":"func","result":{"$type":"box","of":"point"}}}}`, lazetest.NoDocuments))

// The members of probe.
const (
	echo = iota
	onePoint
	number
	points
	boxed
)

// fill is host code of probe, which leaves size bytes in the arena beside each result in memory.
type fill struct {
	x    laze.Interface
	size uint32
}

func (f fill) Interface() laze.Interface { return f.x }

func (f fill) Run(_ context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	if member == number {
		return uint64(f.size), nil
	}
	if _, err := a.New(f.size, 1); err != nil {
		return 0, err
	}
	if member == echo {
		t, _ := f.x.MemberType(echo)
		return t.Result(a, args[0])
	}
	two, err := a.New(16, 4)
	if err != nil {
		return 0, err
	}
	for i := range uint32(4) {
		two.PutU32(4*i, i+1)
	}
	if member == points {
		return two.Elements(2).Arg().Bits, nil
	}
	return two.Arg().Bits, nil
}

// result returns the JSON of the result of member of x, whose pair is at pair, as a host reads it, and frees it.
func result(t *testing.T, x laze.Interface, member uint32, pair uint64) string {
	t.Helper()
	i := 0
	for uint64(addr(state.held[i].pair[:])) != pair {
		i++
	}
	h := &state.held[i]
	if at, n := binary.LittleEndian.Uint32(h.pair[:]), binary.LittleEndian.Uint32(h.pair[4:]); at != h.at || int(n) != len(h.b) {
		t.Errorf("the pair %d, %d of %d bytes at %d", at, n, len(h.b), h.at)
	}
	ty, _ := x.MemberType(member)
	text := lazetest.Must(lazetest.JSON(laze.Value{Type: ty, Arg: lazetest.Must(abi.Arg(ty, h.b, new(laze.Arena)))}))
	Realloc(h.at, uint32(len(h.b)), 1, 0)
	return text
}

// The guest gives the arena that a func worked in, with the result at laze.Reserved, or the text of it. It holds as
// many as MaxBuffers, and gives back what each took.
func TestExport(t *testing.T) {
	x, _ := probe.Interface("probe")
	impl := fill{x, 5}
	in := Realloc(0, 0, 1, 2)
	copy(find(in, 2).b, "hi")
	none := Realloc(0, 0, 1, 0)
	held := used()
	for _, c := range []struct {
		member uint32
		args   []uint64
		want   string
	}{
		{echo, []uint64{uint64(in), 2}, `"hi"`},
		{echo, []uint64{uint64(none), 0}, `""`},
		{onePoint, nil, `{"x":1,"y":2}`},
		{points, nil, `[{"x":1,"y":2},{"x":3,"y":4}]`},
		{boxed, nil, `{"x":1,"y":2}`},
	} {
		var pairs []uint64
		for range MaxBuffers - 2 {
			pairs = append(pairs, Export(impl, c.member, c.args))
		}
		if r := Export(impl, c.member, c.args); r != 0 {
			t.Errorf("func %d: a result at %d, past MaxBuffers", c.member, r)
		}
		for _, pair := range pairs {
			if got := result(t, x, c.member, pair); got != c.want {
				t.Fatalf("func %d of %d: %s, want %s", c.member, c.args, got, c.want)
			}
		}
		if used() != held {
			t.Errorf("func %d: %d bytes held, not %d", c.member, used(), held)
		}
	}
	if r := Export(fill{x, 1 << 20}, echo, []uint64{uint64(in), 2}); r != 0 {
		t.Errorf("a result at %d of a func without room", r)
	}
	Realloc(in, 2, 1, 0)
	Realloc(none, 0, 1, 0)
}

// A call of an export allocates nothing.
func TestExportAllocs(t *testing.T) {
	x, _ := probe.Interface("probe")
	var impl laze.Implementation = fill{x, 2}
	p := Realloc(0, 0, 1, 2)
	raw := []uint64{uint64(p), 2}
	if n := testing.AllocsPerRun(100, func() {
		Export(impl, echo, raw)
		Realloc(state.held[1].at, 2, 1, 0)
		Export(impl, onePoint, nil)
		Realloc(state.held[1].at, uint32(len(state.held[1].b)), 1, 0)
		Export(impl, number, nil)
	}); n != 0 {
		t.Errorf("%v allocations", n)
	}
	Realloc(p, 2, 1, 0)
}

// An integer passes extended to 32 bits. After a refusal an import runs nothing.
func TestImportScalars(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","probe":{"$type":"interface","f":{"$type":"func","params":{"a":"u8","b":"s8","c":"s16"},"result":"u32"}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	var got []uint64
	imported := NewImport(probe, func(raw []uint64) uint64 { got = append(got, raw...); return 5 })
	call := func() (uint64, error) {
		return laze.Call(context.Background(), lazetest.Arena(), imported, 0, []laze.Arg{{Bits: 0x1ff}, {Bits: 0xff}, {Bits: 0xfffe}})
	}
	if out, err := call(); err != nil || out != 5 || !slices.Equal(got, []uint64{0xff, 0xffffffff, 0xfffffffe}) {
		t.Errorf("%d, %v, and the host got %#x", out, err, got)
	}
	state.refused = true
	defer func() { state.refused = false }()
	if _, err := call(); err != errRefused || len(got) != 3 {
		t.Errorf("after a refusal: %v, and the host got %d params", err, len(got))
	}
}

// A scalar result leaves extended to 32 bits too, whatever the implementation left above it. Here the func at the
// place of size gives an s8.
func TestExportScalars(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","probe":{"$type":"interface","a":{"$type":"func"},"b":{"$type":"func"},"c":{"$type":"func","result":"s8"}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	if got := Export(fill{probe, 0x1ff}, number, nil); got != 0xffffffff {
		t.Errorf("an s8 of -1 leaves as %#x", got)
	}
}

// forward is host code whose funcs call the import that it holds, in the arena own if it has one.
type forward struct {
	*Import
	own *laze.Arena
}

func (f forward) Run(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	return laze.Call(ctx, cmp.Or(f.own, a), f.Import, member, args)
}

// The pair of an import's result has to be the buffer that the host made for it.
func TestImportPair(t *testing.T) {
	x, _ := probe.Interface("probe")
	for _, n := range []uint32{4, 6} {
		in := Realloc(0, 0, 1, 2)
		impl := forward{Import: NewImport(x, func([]uint64) uint64 {
			binary.LittleEndian.PutUint32(state.pair[:], Realloc(0, 0, 1, 5))
			binary.LittleEndian.PutUint32(state.pair[4:], n)
			return 0
		}, nil, nil, nil, nil)}
		traps(t, "not of the buffer", func() { Export(impl, echo, []uint64{uint64(in), 2}) })
		Realloc(in, 2, 1, 0)
	}
}

// The result of an import that the guest has no room for ends the call as a refusal does, and the guest serves
// the next.
func TestImportNoRoom(t *testing.T) {
	probe, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:abi","probe":{"$type":"interface","f":{"$type":"func","result":"string"}}}`, lazetest.NoDocuments)).Interface("probe")
	size, runs := uint32(0), 0
	impl := forward{Import: NewImport(probe, func(raw []uint64) uint64 {
		runs++
		// The host writes the pair at raw[0], if it has a buffer.
		if p := Realloc(0, 0, 1, size); p != 0 {
			binary.LittleEndian.PutUint32(state.pair[:], p)
			binary.LittleEndian.PutUint32(state.pair[4:], size)
		}
		return 0
	})}
	for i, c := range []uint32{100, 1 << 20, 100} {
		size = c
		r, h := Export(impl, 0, nil), state.held[0]
		if room := size < 1<<20; r != 0 != room || room && len(h.b) != int(size) || runs != i+1 {
			t.Errorf("a result at %d of %d bytes, want %d, after %d calls", r, len(h.b), size, runs)
		}
		if r != 0 {
			Realloc(h.at, size, 1, 0)
		}
	}
}

// An import takes a sink that the host opened for the export, and no other.
func TestForwardedSinks(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","point":{"$type":"record","x":"u32"},"probe":{"$type":"interface",
		"values":{"$type":"func","params":{"to":{"$type":"sink","of":"point"}}},"bytes":{"$type":"func","params":{"to":{"$type":"sink","of":"u8"}}}}}`
	probe, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("probe")
	var got []uint64
	f := func(raw []uint64) uint64 { got = append(got, raw...); return 0 }
	imported := NewImport(probe, f, f)
	p := &port{fd: 7}
	for i := range probe.Members() {
		for _, own := range []*laze.Arena{nil, lazetest.Arena()} {
			got = nil
			if _, err := laze.Call(context.Background(), lazetest.Arena(), forward{imported, own}, i, []laze.Arg{{Stream: p}}); err != nil || !slices.Equal(got, []uint64{7}) {
				t.Errorf("%s: %v, and the host got %v", probe.MemberName(i), err, got)
			}
		}
		if _, err := laze.Call(context.Background(), lazetest.Arena(), imported, i, []laze.Arg{{Stream: struct {
			io.Writer
			laze.Values
		}{}}}); err == nil || len(got) != 1 {
			t.Errorf("%s: a sink of the guest's own: %v", probe.MemberName(i), err)
		}
	}
}

// broken is host code of the interface probe that leaves the box of its result unset, after the host
// refused a sink if refused is true.
type broken struct {
	fill
	refused bool
}

func (b broken) Run(_ context.Context, a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
	state.refused = b.refused
	v, err := a.New(4, 4)
	return v.Arg().Bits, err
}

// A result that is not valid traps, but not after a refusal, when the host discards the result.
func TestExportInvalidResult(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","node":{"$type":"record","next":{"$type":"box","of":"u32"}},"probe":{"$type":"interface","f":{"$type":"func","result":"node"}}}`
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := l.Interface("probe")
	traps(t, "null_box", func() { Export(broken{fill{x: probe}, false}, 0, nil) })
	if r := Export(broken{fill{x: probe}, true}, 0, nil); r != 0 || state.held[0].at != 0 {
		t.Errorf("a result at %d after a refusal", r)
	}
	state.refused = false
}

// An Import passes text and bytes where they are, and a copy of any other value.
func TestImportArguments(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:abi","names":{"$type":"list","of":"string"},"probe":{"$type":"interface","f":{"$type":"func","params":{"x":"string","y":"names"}}}}`
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := l.Interface("probe")
	names, _ := l.Lookup("names")
	a := lazetest.Arena()
	x := lazetest.Must(a.NewString("before the list"))
	y := lazetest.Must(lazejson.Decode(a, names, strings.NewReader(`["a"`+strings.Repeat(`,"b"`, 9_999)+`]`)))
	copied := lazetest.Must(lazetest.Copy(lazetest.Arena(), y)).Arg.Arena.Bytes()
	start, called := a.Len(), false
	f := NewImport(probe, func(raw []uint64) uint64 {
		called = true
		if uint32(raw[0]) != addr(x.Bytes()) || raw[1] != uint64(x.Len()) {
			t.Error("the text is a copy")
		}
		if b := a.Bytes()[start:]; raw[3] != uint64(len(copied)) || uint32(raw[2]) != addr(a.Bytes()[a.Len()-uint32(raw[3]):]) || !bytes.HasSuffix(b, copied[laze.Reserved:]) {
			t.Error("the list is not a copy that holds nothing else")
		}
		return 0
	})
	if _, err := laze.Call(context.Background(), a, f, 0, []laze.Arg{x.Arg(), y.Arg}); err != nil || !called || a.Len() != start {
		t.Errorf("called %v, %v, and %d bytes more in the arena", called, err, a.Len()-start)
	}
}

// putter is host code whose func puts the points 1 and 2 to its sink of values, and adds the steps that they take to
// took.
type putter struct {
	x    laze.Interface
	took *uint64
}

func (p putter) Interface() laze.Interface { return p.x }

func (p putter) Run(_ context.Context, a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
	for i := range uint32(2) {
		v, err := a.New(8, 4)
		if err != nil {
			return 0, err
		}
		v.PutU32(0, i+1)
		steps := a.Steps()
		if err := args[0].Stream.(laze.Values).Put(v.Arg()); err != nil {
			return 0, err
		}
		*p.took += steps - a.Steps()
	}
	return 0, nil
}

// A guest writes each value that a func puts to the fd of the sink, as an arena that starts with its length. It pays
// for the check of the value and for the copy that it writes.
func TestExportPuts(t *testing.T) {
	l := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:abi","point":{"$type":"record","x":"u32","y":"u32"},
		"ports":{"$type":"interface","points":{"$type":"func","params":{"to":{"$type":"sink","of":"point"}}}}}`, lazetest.NoDocuments))
	x, _ := l.Interface("ports")
	r, w, err := os.Pipe()
	lazetest.Check(err)
	took := uint64(0)
	Export(putter{x, &took}, 0, []uint64{uint64(w.Fd())})
	w.Close()
	if took != 2*(2+1) {
		t.Errorf("two points take %d steps", took)
	}
	out := lazetest.Must(io.ReadAll(r))
	for i := range uint32(2) {
		if len(out) < 16 {
			t.Fatalf("%d bytes left at value %d", len(out), i)
		}
		n := binary.LittleEndian.Uint32(out)
		clear(out[:4])
		v := lazetest.Must(abi.Arg(x.ParamType(0, 0).Elem(), out[:n], new(laze.Arena)))
		if got := v.View().U32(0); n != 16 || got != i+1 {
			t.Errorf("value %d is %d, of %d bytes", i, got, n)
		}
		out = out[n:]
	}
}
