package lazewasm_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazewasm"
)

// link builds the package of the document doc, which uses no other.
func link(t *testing.T, doc string) *laze.Linked {
	t.Helper()
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestContained runs laze/conformance/abi/contained.json.
func TestContained(t *testing.T) {
	var suite struct {
		Schema string
		Cases  []struct {
			Name, Type, JSON, Bytes, Error string
			Off                            uint32
			Contained                      bool
		}
	}
	lazetest.ReadSuite(t, "abi/contained.json", &suite)
	l := link(t, suite.Schema)
	work := laze.Work{Memory: make([]byte, 1<<20)}
	for _, c := range suite.Cases {
		ty, ok := l.Lookup(c.Type)
		if !ok {
			t.Fatalf("%s: no type %s", c.Name, c.Type)
		}
		var v laze.Value
		if c.JSON != "" {
			var a laze.Arena
			var err error
			if v, err = new(lazejson.Codec).Unmarshal(ty, []byte(c.JSON), &a); err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
		} else {
			b, err := hex.DecodeString(c.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			a := laze.MakeArena(b, uint32(len(b)))
			v = laze.Value{Type: ty, View: laze.View{Arena: &a, Offset: c.Off}}
		}
		var copied laze.Arena
		in, err := ty.ContainArg(&work, laze.Arg{Kind: laze.ArgValue, Value: v.View}, &copied)
		contained := in == v.View.Arena
		switch {
		case c.Error != "":
			if err == nil || err.Error() != c.Error {
				t.Errorf("%s: %v, want %s", c.Name, err, c.Error)
			}
		case err != nil:
			t.Errorf("%s: %v", c.Name, err)
		case contained != c.Contained:
			t.Errorf("%s: contained %v, want %v", c.Name, contained, c.Contained)
		}
	}
}

// TestSignatures runs laze/conformance/abi/signatures.json.
func TestSignatures(t *testing.T) {
	var suite struct {
		Schema, Interface, Module string
		Cases                     []struct {
			Member, Export, Result string
			Params                 []string
			Memory                 bool
		}
	}
	lazetest.ReadSuite(t, "abi/signatures.json", &suite)
	x, ok := link(t, suite.Schema).Interface(suite.Interface)
	if !ok {
		t.Fatalf("no interface %s", suite.Interface)
	}
	if m := lazewasm.ModuleName(x); m != suite.Module {
		t.Errorf("module %s, want %s", m, suite.Module)
	}
	for _, c := range suite.Cases {
		j, ok := x.Member(c.Member)
		if !ok {
			t.Fatalf("no member %s", c.Member)
		}
		if e := lazewasm.ExportName(x, j); e != c.Export {
			t.Errorf("%s: export %s, want %s", c.Member, e, c.Export)
		}
		var params []string
		for p := range x.Params(j) {
			for _, v := range lazewasm.Params(x.ParamType(j, p)) {
				params = append(params, v.String())
			}
		}
		result, memory := "", false
		if ty, ok := x.MemberType(j); ok {
			result, memory = lazewasm.Result(ty).String(), ty.ArgKind() != laze.ArgScalar
		}
		if !slices.Equal(params, c.Params) && len(params)+len(c.Params) > 0 || result != c.Result || memory != c.Memory {
			t.Errorf("%s: %v -> %q, memory %v; want %v -> %q, memory %v", c.Member, params, result, memory, c.Params, c.Result, c.Memory)
		}
	}
}

// guest is a guest whose funcs give back the core result r. Its memory starts with that of a result.
type guest struct {
	mem   []byte
	r     uint64
	calls int
	core  []uint64 // the params of the last call
	sent  []byte   // the bytes of the last argument in memory
	held  int      // the regions it holds
}

func (g *guest) Memory() []byte { return g.mem }

// Realloc gives each buffer the end of the memory.
func (g *guest) Realloc(_ context.Context, _, old, _, size uint32) (uint32, error) {
	if old != 0 {
		g.held--
		return 0, nil
	}
	g.held++
	g.mem = append(g.mem, make([]byte, size)...)
	g.sent = g.mem[len(g.mem)-int(size):]
	return uint32(len(g.mem)) - size, nil
}

func (g *guest) Func(_ context.Context, _ laze.Interface, _ uint32, params []uint64) (uint64, error) {
	g.calls++
	g.core = slices.Clone(params)
	g.held += int(min(g.r, 1)) // the result, which the host frees
	return g.r, nil
}

// An argument that is not valid fails its call before the guest, which would trap, so the instance
// takes later calls.
func TestBadArguments(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","e":{"$type":"enum","cases":["a","b"]},"f":{"$type":"flags","flags":["a","b"]},
		"i":{"$type":"interface","text":{"$type":"func","params":{"x":"string"}},"enum":{"$type":"func","params":{"x":"e"}},"flags":{"$type":"func","params":{"x":"f"}}}}`).Interface("i")
	g := new(guest)
	h := lazewasm.NewHost(g)
	for i, c := range []struct{ bad, good laze.Arg }{
		{laze.Arg{Kind: laze.ArgText, Bytes: []byte("a\xff")}, laze.Arg{Kind: laze.ArgText, Bytes: []byte("a")}},
		{laze.Arg{Bits: 2}, laze.Arg{Bits: 1}},
		{laze.Arg{Bits: 4}, laze.Arg{Bits: 3}},
	} {
		call := func(a laze.Arg) error {
			return laze.Call(context.Background(), h.Export(x), &laze.Work{Memory: make([]byte, 1<<20)}, uint32(i), []laze.Arg{a}, laze.View{})
		}
		if err := call(c.bad); err == nil || g.calls != i {
			t.Errorf("%s: a bad argument: %v after %d calls", x.MemberName(uint32(i)), err, g.calls)
		}
		if err := call(c.good); err != nil || g.calls != i+1 {
			t.Errorf("%s: the next call: %v after %d calls", x.MemberName(uint32(i)), err, g.calls)
		}
	}
}

// An i32 that a guest gives may have anything in the bits above, as wazero's compiler leaves them. One that
// it gets is an integer extended to 32 bits, whatever the bits above it in the laze.Arg.
func TestCoreScalars(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","e":{"$type":"enum","cases":["a","b"]},"f":{"$type":"flags","flags":["a","b"]},
		"i":{"$type":"interface","bool":{"$type":"func","params":{"x":"bool"},"result":"bool"},"char":{"$type":"func","params":{"x":"char"},"result":"char"},
		"enum":{"$type":"func","params":{"x":"e"},"result":"e"},"flags":{"$type":"func","params":{"x":"f"},"result":"f"},
		"s8":{"$type":"func","params":{"x":"s8"},"result":"s8"},"u8":{"$type":"func","params":{"x":"u8"},"result":"u8"},
		"s16":{"$type":"func","params":{"x":"s16"},"result":"s16"},"s64":{"$type":"func","params":{"x":"s64"},"result":"s64"}}}`).Interface("i")
	for i, c := range []struct{ arg, sent, given, want uint64 }{
		{1, 1, 0xffffffff_00000001, 1},
		{1, 1, 0xffffffff_00000001, 1},
		{1, 1, 0xffffffff_00000001, 1},
		{1, 1, 0xffffffff_00000001, 1},
		{0xff, 0xffffffff, 0x1_ffffffff, math.MaxUint64},
		{0x1ff, 0xff, 0x1_000000ff, 0xff},
		{0xffff, 0xffffffff, 0x1_ffffffff, math.MaxUint64},
		{1 << 40, 1 << 40, 1 << 40, 1 << 40},
	} {
		g := &guest{r: c.given}
		h := lazewasm.NewHost(g)
		ty, _ := x.MemberType(uint32(i))
		out := lazetest.Must(ty.New(new(laze.Arena)))
		err := laze.Call(context.Background(), h.Export(x), &laze.Work{Memory: make([]byte, 1<<20)}, uint32(i), []laze.Arg{{Bits: c.arg}}, out)
		if err != nil || g.core[0] != c.sent || ty.Bits(out) != c.want {
			t.Errorf("%s: %v, sent %#x, want %#x, got %#x, want %#x", x.MemberName(uint32(i)), err, g.core, c.sent, ty.Bits(out), c.want)
		}
	}
}

// still is a guest of one func that gives back the length of its argument in memory, in a memory that does
// not grow.
type still struct{ mem [1 << 10]byte }

func (g *still) Memory() []byte { return g.mem[:] }

func (g *still) Realloc(context.Context, uint32, uint32, uint32, uint32) (uint32, error) {
	return 8, nil
}

func (g *still) Func(_ context.Context, _ laze.Interface, _ uint32, params []uint64) (uint64, error) {
	return params[1], nil
}

// A call allocates nothing, also when it copies an argument that is not contained.
func TestCallAllocs(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","names":{"$type":"list","of":"string"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"x":"names"},"result":"u32"}}}`)
	x, _ := l.Interface("i")
	names, _ := l.Lookup("names")
	var a laze.Arena
	lazetest.Must(a.NewString("before the list"))
	v := lazetest.Must(new(lazejson.Codec).Unmarshal(names, []byte(`["a","b"]`), &a))
	ty, _ := x.MemberType(0)
	out := lazetest.Must(ty.New(&a))
	export := lazewasm.NewHost(new(still)).Export(x)
	args := []laze.Arg{{Kind: laze.ArgList, List: v.View.List(0)}}
	memory, work := make([]byte, 1<<10), new(laze.Work)
	if n := testing.AllocsPerRun(10, func() {
		*work = laze.Work{Memory: memory}
		if err := laze.Call(context.Background(), export, work, 0, args, out); err != nil {
			t.Fatal(err)
		}
	}); n != 0 || out.U32(0) == 0 {
		t.Errorf("%v allocations, and a result of %d", n, out.U32(0))
	}
}

// A result that the Work or the arena of out has no room for fails too_large, frees the guest's memory,
// and leaves the instance to later calls. One that is not valid breaks the instance.
func TestResults(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","names":{"$type":"list","of":"string"},"f":{"$type":"flags","flags":["a","b"]},
		"i":{"$type":"interface","names":{"$type":"func","result":"names"},"flags":{"$type":"func","result":"f"}}}`)
	x, _ := l.Interface("i")
	names, _ := l.Lookup("names")
	var from laze.Arena
	want := `["` + strings.Repeat(`a name","`, 999) + `"]`
	if _, err := new(lazejson.Codec).Unmarshal(names, []byte(want), &from); err != nil {
		t.Fatal(err)
	}
	// The value is at 16, and its pair at 8.
	mem := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(make([]byte, 8), 16), from.Len())
	g := &guest{mem: append(mem, from.Bytes()...), r: 8}
	h := lazewasm.NewHost(g)
	call := func(work *laze.Work, a *laze.Arena) (laze.View, error) {
		out, err := names.New(a)
		if err != nil {
			t.Fatal(err)
		}
		return out, laze.Call(context.Background(), h.Export(x), work, 0, nil, out)
	}
	small := laze.MakeArena(nil, 1000)
	for _, c := range []struct {
		what string
		work laze.Work
		a    *laze.Arena
	}{{"a small Work", laze.Work{Memory: make([]byte, 1000)}, new(laze.Arena)}, {"a small arena", laze.Work{Memory: make([]byte, 1<<20)}, &small}} {
		if _, err := call(&c.work, c.a); !errors.Is(err, laze.ErrTooLarge) || err.Error() != "too_large" || g.held != 0 {
			t.Errorf("%s: %v, and the guest holds %d regions", c.what, err, g.held)
		}
		out, err := call(&laze.Work{Memory: make([]byte, 1<<20)}, new(laze.Arena))
		if err != nil {
			t.Fatalf("after %s: %v", c.what, err)
		}
		got, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Value{Type: names, View: out})
		if string(got) != want || err != nil {
			t.Errorf("after %s: %d bytes of JSON, want %d, %v", c.what, len(got), len(want), err)
		}
	}
	g.r = 4 // flags with a bit past the last
	flags, _ := l.Lookup("f")
	for range 2 {
		out, _ := flags.New(new(laze.Arena))
		if err := laze.Call(context.Background(), h.Export(x), &laze.Work{Memory: make([]byte, 1<<20)}, 1, nil, out); err == nil || out.U8(0) != 0 {
			t.Errorf("flags of 4: %v, and out is %d", err, out.U8(0))
		}
		g.r = 1 // The instance is broken, so good flags don't help.
	}
}

// An argument that shares memory is copied, so the guest gets a value that shares none. What the copy
// would read is valid, and as large as a call may send.
func TestSharedArguments(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","r":{"$type":"record","a":"string","b":"string","c":"string"},
		"node":{"$type":"record","x":{"$type":"option","of":{"$type":"box","of":"node"}},"y":{"$type":"option","of":{"$type":"box","of":"node"}},"pad":{"$type":"list","of":"u8","len":1008}},
		"i":{"$type":"interface","r":{"$type":"func","params":{"x":"r"}},"node":{"$type":"func","params":{"x":"node"}}}}`)
	x, _ := l.Interface("i")
	// Copies that are more than the Work allows together, each of a list of lists that share their elements.
	lists := link(t, `{"$schema":"laze:schema","$package":"example:case","l":{"$type":"list","of":{"$type":"list","of":"u8"}},
		"i":{"$type":"interface","f":{"$type":"func","params":{"x":"l","y":"l"}}}}`)
	var a laze.Arena
	bytes := lazetest.Must(a.NewBytes(make([]byte, 1000)))
	list := lazetest.Must(a.NewList(40, 8, 4))
	for i := range list.Len() {
		list.Index(i, 8).PutList(0, bytes)
	}
	arg := laze.Arg{Kind: laze.ArgList, List: list}
	two, _ := lists.Interface("i")
	for most, want := range map[int]bool{70_000: false, 90_000: true} {
		g := new(guest)
		err := laze.Call(context.Background(), lazewasm.NewHost(g).Export(two), &laze.Work{Memory: make([]byte, most)}, 0, []laze.Arg{arg, arg}, laze.View{})
		if (err == nil) != want || err != nil && !errors.Is(err, laze.ErrTooLarge) {
			t.Errorf("two copies of 40 KB in a Work of %d: %v after %d calls", most, err, g.calls)
		}
	}
	// A record whose a and b are one string of 1 byte at 32, and c the n bytes at ptr.
	record := func(ptr, n uint32) []byte {
		b := make([]byte, 34)
		for i, w := range []uint32{32, 1, 32, 1, ptr, n} {
			binary.LittleEndian.PutUint32(b[8+4*i:], w)
		}
		b[32], b[33] = 'a', 0xff
		return b
	}
	// A chain of n nodes of 1024 bytes, whose x and y are both the next. In a cycle, that of the last is
	// the first.
	chain := func(n int, cycle bool) []byte {
		b := make([]byte, 8+1024*n)
		for i := range n {
			node, next := b[8+1024*i:], uint32(8+1024*((i+1)%n))
			if next == 8 && !cycle {
				break
			}
			node[0], node[8] = 1, 1
			binary.LittleEndian.PutUint32(node[4:], next)
			binary.LittleEndian.PutUint32(node[12:], next)
		}
		return b
	}
	for _, c := range []struct {
		what   string
		member uint32
		mem    []byte
		want   string
	}{
		{"a record", 0, record(32, 1), ""},
		{"a string out of bounds", 0, record(1<<31, 1), "call_failed: an argument is not valid: out_of_bounds at offset 2147483648"},
		{"a string that is not UTF-8", 0, record(33, 1), "call_failed: an argument is not valid: bad_utf8 at offset 33"},
		{"a string in the reserved bytes", 0, record(1, 1), "call_failed: an argument is not valid: overlap at offset 1"},
		{"a short chain", 1, chain(4, false), ""},
		{"a long chain", 1, chain(40, false), "too_large"},
		{"a cycle", 1, chain(1, true), "call_failed: an argument is not valid: depth_limit at offset 8"},
	} {
		g := new(guest)
		a := laze.MakeArena(c.mem, uint32(len(c.mem)))
		arg := laze.Arg{Kind: laze.ArgValue, Value: laze.View{Arena: &a, Offset: laze.Reserved}}
		err := laze.Call(context.Background(), lazewasm.NewHost(g).Export(x), &laze.Work{Memory: make([]byte, 1<<20)}, c.member, []laze.Arg{arg}, laze.View{})
		if c.want != "" {
			if err == nil || err.Error() != c.want || g.calls != 0 {
				t.Errorf("%s: %v after %d calls, want %s", c.what, err, g.calls, c.want)
			}
			continue
		}
		sent := laze.MakeArena(g.sent, uint32(len(g.sent)))
		v := laze.Value{Type: x.ParamType(c.member, 0), View: laze.View{Arena: &sent, Offset: laze.Reserved}}
		if _, bad := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, v); err != nil || bad != nil {
			t.Errorf("%s: %v, and what is sent: %v", c.what, err, bad)
		}
	}
}

// importing is a guest whose export runs run, and whose cabi_realloc runs realloc if it is set.
type importing struct {
	guest
	run, realloc func() (uint64, error)
}

func (g *importing) Func(context.Context, laze.Interface, uint32, []uint64) (uint64, error) {
	return g.run()
}

func (g *importing) Realloc(ctx context.Context, ptr, old, align, size uint32) (uint32, error) {
	if g.realloc != nil {
		if _, err := g.realloc(); err != nil {
			return 0, err
		}
	}
	return g.guest.Realloc(ctx, ptr, old, align, size)
}

// host is host code of the interface i, of which each member runs f.
type host struct {
	x laze.Interface
	f func(work *laze.Work, args []laze.Arg, out laze.View) error
}

func (h host) Interface() laze.Interface { return h.x }

func (h host) Height() uint32 { return 0 }

func (h host) Call(_ context.Context, work *laze.Work, _ uint32, args []laze.Arg, out laze.View) error {
	return h.f(work, args, out)
}

// The imports of a guest run in the work of the call of its export. One that has no room there fails the
// call, and leaves the instance to later calls. One outside a call fails busy.
func TestImports(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface","name":{"$type":"func","params":{"n":"u32"},"result":"string"}}}`).Interface("i")
	f, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","e":{"$type":"interface","run":{"$type":"func","params":{"s":"string"}}}}`).Interface("e")
	ctx := context.Background()
	g := new(importing)
	h := lazewasm.NewHost(g)
	name := host{x, func(_ *laze.Work, args []laze.Arg, out laze.View) error {
		s, err := out.Arena.NewString(strings.Repeat("n", int(args[0].Bits)))
		if err != nil {
			return err
		}
		out.PutU32(0, s.Offset())
		out.PutU32(4, s.Len())
		return nil
	}}
	size := uint64(0)
	serve := func() (uint64, error) { return h.Serve(ctx, name, 0, []uint64{size, 0}) }
	g.run, g.mem = serve, make([]byte, 8)
	call := func() error {
		return laze.Call(ctx, h.Export(f), &laze.Work{Memory: make([]byte, 1<<10)}, 0, []laze.Arg{{Kind: laze.ArgText, Bytes: []byte("a")}}, laze.View{})
	}
	for _, c := range []struct {
		size uint64
		want bool
	}{{100, true}, {2000, false}, {100, true}} {
		size = c.size
		if err := call(); (err == nil) != c.want || err != nil && (!errors.Is(err, laze.ErrTooLarge) || err.Error() != "too_large") {
			t.Errorf("a name of %d bytes: %v", size, err)
		}
	}
	// Without a result in memory the guest can't tell, so the instance is broken, by the same error.
	count, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","c":{"$type":"interface","n":{"$type":"func","result":"u32"}}}`).Interface("c")
	big := host{count, func(work *laze.Work, _ []laze.Arg, _ laze.View) error { _, err := work.Arena(2000); return err }}
	g.run = func() (uint64, error) { return h.Serve(ctx, big, 0, nil) }
	for _, want := range []string{"too_large", "call_failed: the instance is broken: laze: too large"} {
		if err := call(); err == nil || err.Error() != want {
			t.Errorf("an import of a scalar: %v, want %s", err, want)
		}
	}
	g.run, h = serve, lazewasm.NewHost(g)
	if _, err := serve(); err == nil || err.Error() != "busy" {
		t.Errorf("an import outside a call: %v", err)
	}
	g.realloc = serve
	if err := call(); err == nil || err.Error() != "call_failed: busy" {
		t.Errorf("an import of cabi_realloc: %v", err)
	}
}

// A guest that passes a sink of values to an import that writes values of another type breaks the call, and
// the caller's sink gets none that is not of its type.
func TestSinkOfAnotherType(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","name":{"$type":"record","s":"string"},"point":{"$type":"record","x":"u32","y":"u32"},
		"e":{"$type":"interface","names":{"$type":"func","params":{"to":{"$type":"sink","of":"name"}}}},"i":{"$type":"interface","points":{"$type":"func","params":{"to":{"$type":"sink","of":"point"}}}}}`)
	e, _ := l.Interface("e")
	i, _ := l.Interface("i")
	point, _ := l.Lookup("point")
	ctx := context.Background()
	g := new(importing)
	h := lazewasm.NewHost(g)
	points := host{i, func(work *laze.Work, args []laze.Arg, _ laze.View) error {
		v := lazetest.Must(point.New(lazetest.Must(work.Arena(100))))
		v.PutU32(0, 1<<30)
		v.PutU32(4, 100)
		return args[0].Sink.Put(v)
	}}
	g.run = func() (uint64, error) { return h.Serve(ctx, points, 0, []uint64{lazewasm.FirstPort}) }
	put := laze.Sink{Values: laze.ValuesFunc(func(laze.View) error { t.Error("the sink got a point"); return nil })}
	err := laze.Call(ctx, h.Export(e), &laze.Work{Memory: make([]byte, 1<<10)}, 0, []laze.Arg{{Kind: laze.ArgValues, Sink: put}}, laze.View{})
	if err == nil || err.Error() != "call_failed: an fd of values of another type: out_of_bounds at offset 1073741824" {
		t.Error(err)
	}
}

// What a sink takes of the Work is given back after each write, and what the sinks of values take is given back
// before the result is read. A sink that panics breaks the instance.
func TestSinksOfTheWork(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","r":{"$type":"record","s":{"$type":"list","of":"u32"}},
		"e":{"$type":"interface","f":{"$type":"func","params":{"a":{"$type":"sink","of":"u8"},"b":{"$type":"sink","of":"r"},"c":{"$type":"sink","of":"r"},"d":{"$type":"sink","of":"r"}},"result":"r"}}}`)
	e, _ := l.Interface("e")
	r, _ := l.Lookup("r")
	ctx := context.Background()
	// The value is at 16, its pair at 8, and what the guest writes at 0, by its pair at 24_100.
	var a laze.Arena
	lazetest.Must(r.New(&a))
	numbers := lazetest.Must(a.NewList(5000, 4, 4))
	v := laze.View{Arena: &a, Offset: laze.Reserved}
	v.PutList(0, numbers)
	mem := make([]byte, 24_200)
	binary.LittleEndian.PutUint32(mem[8:], 16)
	binary.LittleEndian.PutUint32(mem[12:], a.Len())
	copy(mem[16:], a.Bytes())
	binary.LittleEndian.PutUint32(mem[24_104:], 1)
	g := new(importing)
	g.mem = mem
	h := lazewasm.NewHost(g)
	g.run = func() (uint64, error) {
		for range 100 {
			if errno, err := h.FdWrite(mem, lazewasm.FirstPort, 24_100, 1, 24_108); errno != 0 || err != nil {
				return 0, errors.New("a write fails")
			}
		}
		g.held++
		return 8, nil
	}
	work := laze.Work{Memory: make([]byte, 6000)}
	panics := false
	sink := writerFunc(func(b []byte) (int, error) {
		if panics {
			panic("a bug")
		}
		_, err := work.Arena(100)
		return len(b), err
	})
	call := func() error {
		args := []laze.Arg{{Kind: laze.ArgSink, Sink: laze.MakeSink(sink)}, {Kind: laze.ArgValues}, {Kind: laze.ArgValues}, {Kind: laze.ArgValues}}
		return laze.Call(ctx, h.Export(e), &work, 0, args, lazetest.Must(r.New(new(laze.Arena))))
	}
	if err := call(); err != nil {
		t.Error(err)
	}
	func() {
		defer func() { recover() }()
		panics = true
		call()
	}()
	panics = false
	if err := call(); err == nil || err.Error() != "call_failed: the instance is broken: a call of it panicked" {
		t.Errorf("a call after a panic: %v", err)
	}
}

type writerFunc func(b []byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
