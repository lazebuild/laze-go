package lazewasm_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/valid"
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
	var work laze.Work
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
		contained, err := valid.IsContained(ty.Linked, ty.Index, v.View.Arena.Bytes(), v.View.Offset, valid.Work(&work))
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
	sent  []byte // the bytes of the last argument in memory
	held  int    // the regions it holds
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

func (g *guest) Func(context.Context, laze.Interface, uint32, []uint64) (uint64, error) {
	g.calls++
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
			return h.Export(x).Call(context.Background(), new(laze.Work), uint32(i), []laze.Arg{a}, laze.View{})
		}
		if err := call(c.bad); err == nil || g.calls != i {
			t.Errorf("%s: a bad argument: %v after %d calls", x.MemberName(uint32(i)), err, g.calls)
		}
		if err := call(c.good); err != nil || g.calls != i+1 {
			t.Errorf("%s: the next call: %v after %d calls", x.MemberName(uint32(i)), err, g.calls)
		}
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
		return out, h.Export(x).Call(context.Background(), work, 0, nil, out)
	}
	small := laze.MakeArena(nil, 1000)
	for _, c := range []struct {
		what string
		work laze.Work
		a    *laze.Arena
	}{{"a small Work", laze.Work{Max: 1000}, new(laze.Arena)}, {"a small arena", laze.Work{}, &small}} {
		if _, err := call(&c.work, c.a); !errors.Is(err, laze.ErrTooLarge) || err.Error() != "too_large" || g.held != 0 {
			t.Errorf("%s: %v, and the guest holds %d regions", c.what, err, g.held)
		}
		out, err := call(new(laze.Work), new(laze.Arena))
		if err != nil {
			t.Fatalf("after %s: %v", c.what, err)
		}
		got, err := new(lazejson.Codec).MarshalAppend(nil, new(laze.Work), laze.Value{Type: names, View: out})
		if string(got) != want || err != nil {
			t.Errorf("after %s: %d bytes of JSON, want %d, %v", c.what, len(got), len(want), err)
		}
	}
	g.r = 4 // flags with a bit past the last
	flags, _ := l.Lookup("f")
	for range 2 {
		out, _ := flags.New(new(laze.Arena))
		if err := h.Export(x).Call(context.Background(), new(laze.Work), 1, nil, out); err == nil || out.U8(0) != 0 {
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
		err := lazewasm.NewHost(g).Export(x).Call(context.Background(), new(laze.Work), c.member, []laze.Arg{arg}, laze.View{})
		if c.want != "" {
			if err == nil || err.Error() != c.want || g.calls != 0 {
				t.Errorf("%s: %v after %d calls, want %s", c.what, err, g.calls, c.want)
			}
			continue
		}
		sent := laze.MakeArena(g.sent, uint32(len(g.sent)))
		v := laze.Value{Type: x.ParamType(c.member, 0), View: laze.View{Arena: &sent, Offset: laze.Reserved}}
		if _, bad := laze.Validate(new(laze.Work), v); err != nil || bad != nil {
			t.Errorf("%s: %v, and what is sent: %v", c.what, err, bad)
		}
	}
}
