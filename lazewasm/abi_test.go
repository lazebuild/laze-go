package lazewasm_test

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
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

// TestValues runs laze/conformance/abi/values.json. A value goes to a guest, which gives it back. A region of a guest
// is read as a result, and as the argument of an import, whose result is then the guest's.
func TestValues(t *testing.T) {
	var suite struct {
		Schema string
		Cases  []struct {
			Name, Type, JSON, Bytes, Sent, Received, Error string
			Off                                            uint32
		}
	}
	lazetest.ReadSuite(t, "abi/values.json", &suite)
	for _, c := range suite.Cases {
		l := link(t, strings.TrimSuffix(suite.Schema, "}")+strings.ReplaceAll(
			`,"i":{"$type":"interface","same":{"$type":"func","params":{"x":"T"},"result":"T"},"give":{"$type":"func","result":"T"}}}`, "T", c.Type))
		x, _ := l.Interface("i")
		same, _ := x.Member("same")
		give, _ := x.Member("give")
		ty, _ := l.Lookup(c.Type)
		g := new(importing)
		h := lazewasm.NewHost(g)
		// call returns the JSON of the result of a call in a.
		call := func(a *laze.Arena, member uint32, args ...laze.Arg) (string, error) {
			bits, err := laze.Call(t.Context(), a, h.Export(x), member, args)
			if err != nil {
				return "", err
			}
			return lazetest.JSON(laze.Value{Type: ty, Arg: laze.Arg{Arena: a, Bits: bits}})
		}
		check := func(got, want string, err error) {
			if c.Error != "" && (err == nil || !strings.HasSuffix(err.Error(), ": "+c.Error)) || c.Error == "" && (err != nil || got != want) {
				t.Errorf("%s: %s, %v, want %s %s", c.Name, got, err, want, c.Error)
			}
		}
		if c.Received != "" {
			b := lazetest.Unhex(t, c.Received)
			copied := host{x, func(a *laze.Arena, args []laze.Arg) (uint64, error) {
				y, err := ty.Copy(a, args[0])
				return y.Bits, err
			}}
			for _, run := range []func() (uint64, error){
				func() (uint64, error) { return 0, nil },
				func() (uint64, error) { return h.Serve(t.Context(), copied, same, []uint64{8, uint64(len(b)), 0}) },
			} {
				// The pair of the region is at 0, and the region at 8.
				g.mem = append(binary.LittleEndian.AppendUint32([]byte{8, 0, 0, 0}, uint32(len(b))), b...)
				g.run, h = run, lazewasm.NewHost(g)
				got, err := call(lazetest.Arena(), give)
				check(got, c.JSON, err)
			}
			continue
		}
		var v laze.Value
		if c.JSON != "" {
			v = lazetest.Must(lazejson.Decode(lazetest.Arena(), ty, strings.NewReader(c.JSON)))
		} else {
			v = ty.At(laze.View{Arena: laze.OpenArena(lazetest.Unhex(t, c.Bytes)), Offset: c.Off})
		}
		g.run = func() (uint64, error) {
			binary.LittleEndian.PutUint32(g.mem, uint32(g.core[0]))
			binary.LittleEndian.PutUint32(g.mem[4:], uint32(g.core[1]))
			return 0, nil
		}
		a := lazetest.Arena()
		got, err := call(a, same, v.Arg)
		want := ""
		if err == nil {
			want = lazetest.Must(lazetest.JSON(v))
		}
		check(got, want, err)
		if sent := hex.EncodeToString(g.sent); sent != c.Sent {
			t.Errorf("%s: sent as %s, want %s", c.Name, sent, c.Sent)
		}
		if received := hex.EncodeToString(a.Bytes()); err == nil && ty.Pass() == laze.PassPlace && ty.Kind() != "box" && received != c.Sent {
			t.Errorf("%s: received as %s, want %s", c.Name, received, c.Sent)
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
			result, memory = lazewasm.Result(ty).String(), ty.Pass() != laze.PassBits
		}
		if !slices.Equal(params, c.Params) && len(params)+len(c.Params) > 0 || result != c.Result || memory != c.Memory {
			t.Errorf("%s: %v -> %q, memory %v; want %v -> %q, memory %v", c.Member, params, result, memory, c.Params, c.Result, c.Memory)
		}
	}
}

// guest is a guest whose funcs give back the core result r. Its memory starts with that of a result.
type guest struct {
	full  bool // whether it has no room for a buffer
	mem   []byte
	r     uint64
	calls int
	core  []uint64 // the params of the last call
	sent  []byte   // the bytes of the last argument in memory
	held  int      // the regions it holds
}

func (g *guest) Memory() []byte { return g.mem }

// Realloc gives each buffer the end of the memory.
func (g *guest) Realloc(_ context.Context, ptr, _, _, size uint32) (uint32, error) {
	if ptr != 0 {
		g.held--
		return 0, nil
	}
	if g.full {
		return 0, nil
	}
	g.held++
	g.mem = append(g.mem, make([]byte, max(laze.Reserved-len(g.mem), 0)+int(size))...)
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
// takes later calls. The guest holds no buffer of such a call.
func TestBadArguments(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","e":{"$type":"enum","cases":["a","b"]},"f":{"$type":"flags","flags":["a","b"]},
		"i":{"$type":"interface","text":{"$type":"func","params":{"x":"string"}},"enum":{"$type":"func","params":{"x":"e"}},"flags":{"$type":"func","params":{"x":"f"}},
			"bytes":{"$type":"func","params":{"x":{"$type":"list","of":"u8"}}}}}`).Interface("i")
	g := new(guest)
	h := lazewasm.NewHost(g)
	long := laze.OpenArena(make([]byte, 1<<28))
	for i, c := range []struct{ bad, good laze.Arg }{
		{laze.String(lazetest.Must(lazetest.Arena().NewBytes([]byte("a\xff")))).Arg(), lazetest.Must(lazetest.Arena().NewString("a")).Arg()},
		{laze.Arg{Bits: 2}, laze.Arg{Bits: 1}},
		{laze.Arg{Bits: 4}, laze.Arg{Bits: 3}},
		{laze.Arg{Arena: long, Bits: 1 << 28 << 32}, laze.Arg{Arena: long, Bits: 1 << 32}},
	} {
		call := func(x0 laze.Arg) error {
			_, err := laze.Call(context.Background(), lazetest.Arena(), h.Export(x), uint32(i), []laze.Arg{x0})
			return err
		}
		if err := call(c.bad); err == nil || g.calls != i || g.held != 0 {
			t.Errorf("%s: a bad argument: %v after %d calls, with %d buffers held", x.MemberName(uint32(i)), err, g.calls, g.held)
		}
		if err := call(c.good); err != nil || g.calls != i+1 {
			t.Errorf("%s: the next call: %v after %d calls", x.MemberName(uint32(i)), err, g.calls)
		}
	}
}

// A scalar crosses to a guest and back as the low 32 bits of a core value, to which a narrow integer is
// extended. The bits above may be anything, as wazero's compiler leaves them. A bool, a char, an enum or flags
// that is not a value of its type fails before the guest, which would trap.
func TestScalars(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","ab":{"$type":"enum","cases":["a","b"]},"f":{"$type":"flags","flags":["a","b"]},
		"i":{"$type":"interface","bool":{"$type":"func","params":{"x":"bool"},"result":"bool"},"char":{"$type":"func","params":{"x":"char"},"result":"char"},
		"enum":{"$type":"func","params":{"x":"ab"},"result":"ab"},"flags":{"$type":"func","params":{"x":"f"},"result":"f"},
		"s8":{"$type":"func","params":{"x":"s8"},"result":"s8"},"u8":{"$type":"func","params":{"x":"u8"},"result":"u8"},
		"s16":{"$type":"func","params":{"x":"s16"},"result":"s16"},"u16":{"$type":"func","params":{"x":"u16"},"result":"u16"},
		"s64":{"$type":"func","params":{"x":"s64"},"result":"s64"}}}`).Interface("i")
	const bits = 0xf6f5f4f3
	for i, c := range []struct{ bits, bad, core uint64 }{
		{1, 2, 1}, {'a', 0xd800, 'a'}, {1, 2, 1}, {3, 4, 3},
		{bits, 0, 0xfffffff3}, {bits, 0, 0xf3}, {bits, 0, 0xfffff4f3}, {bits, 0, 0xf4f3}, {bits << 32, 0, bits << 32},
	} {
		member := uint32(i)
		name, above := x.MemberName(member), uint64(7<<32)
		if name == "s64" {
			above = 0
		}
		// The guest passes its param to host code of the same func, which gives it back, and returns that.
		var param uint64
		g := new(importing)
		h := lazewasm.NewHost(g)
		same := host{x, func(a *laze.Arena, args []laze.Arg) (uint64, error) {
			return args[0].Bits, nil
		}}
		g.run = func() (uint64, error) {
			param = g.core[0]
			r, err := h.Serve(t.Context(), same, member, []uint64{param | above})
			return r | above, err
		}
		call := func(bits uint64) (uint64, error) {
			return laze.Call(t.Context(), lazetest.Arena(), h.Export(x), member, []laze.Arg{{Bits: bits}})
		}
		if c.bad != 0 {
			if _, err := call(c.bad); err == nil || g.calls != 0 {
				t.Errorf("%s of %#x: %v after %d calls", name, c.bad, err, g.calls)
			}
		}
		if r, err := call(c.bits); err != nil || param != c.core || r != c.core {
			t.Errorf("%s of %#x: the guest got %#x and gave %#x, %v, want %#x", name, c.bits, param, r, err, c.core)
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

// A call allocates nothing.
func TestCallAllocs(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","names":{"$type":"list","of":"string"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"x":"names"},"result":"u32"}}}`)
	x, _ := l.Interface("i")
	names, _ := l.Lookup("names")
	v := lazetest.Must(lazejson.Decode(lazetest.Arena(), names, strings.NewReader(`["a","b"]`)))
	export := lazewasm.NewHost(new(still)).Export(x)
	args := []laze.Arg{v.Arg}
	a, size := laze.NewArena(make([]byte, 1<<10), 1<<20), uint64(0)
	if n := testing.AllocsPerRun(10, func() {
		var err error
		if size, err = laze.Call(context.Background(), a, export, 0, args); err != nil {
			t.Fatal(err)
		}
	}); n != 0 || size == 0 {
		t.Errorf("%v allocations, and a result of %d", n, size)
	}
}

// A result that the arena has no room for fails its call, frees the guest's memory,
// and leaves the instance to later calls. One that is not valid breaks the instance.
func TestResults(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","names":{"$type":"list","of":"string"},"f":{"$type":"flags","flags":["a","b"]},
		"i":{"$type":"interface","names":{"$type":"func","result":"names"},"flags":{"$type":"func","result":"f"}}}`)
	x, _ := l.Interface("i")
	names, _ := l.Lookup("names")
	from := lazetest.Arena()
	want := `["` + strings.Repeat(`a name","`, 999) + `"]`
	if _, err := lazejson.Decode(from, names, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	// The value is at 16, and its pair at 8.
	mem := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(make([]byte, 8), 16), from.Len())
	g := &guest{mem: append(mem, from.Bytes()...), r: 8}
	h := lazewasm.NewHost(g)
	call := func(size int) (laze.Value, error) {
		a := laze.NewArena(make([]byte, size), 1<<20)
		bits, err := laze.Call(context.Background(), a, h.Export(x), 0, []laze.Arg{})
		if err != nil {
			return laze.Value{}, err
		}
		return laze.Value{Type: names, Arg: laze.Arg{Arena: a, Bits: bits}}, nil
	}
	for _, size := range []int{1000, len(g.mem) - 100} {
		if _, err := call(size); err != laze.ErrTooLarge || g.held != 0 {
			t.Errorf("%d bytes: %v, and the guest holds %d regions", size, err, g.held)
		}
		out, err := call(1 << 20)
		if err != nil {
			t.Fatalf("after %d bytes: %v", size, err)
		}
		got, err := lazetest.JSON(out)
		if got != want || err != nil {
			t.Errorf("after %d bytes: %d bytes of JSON, want %d, %v", size, len(got), len(want), err)
		}
	}
	g.r = 4 // flags with a bit past the last
	for range 2 {
		if bits, err := laze.Call(context.Background(), lazetest.Arena(), h.Export(x), 1, []laze.Arg{}); err == nil {
			t.Errorf("flags of 4: %d", bits)
		}
		g.r = 1 // The instance is broken, so good flags don't help.
	}
}

// A call pays for what it checks and copies: an argument, a value that the guest writes to a sink, and a result. One
// that can't pay fails with cost_limit and frees the guest's memory, and the instance takes later calls.
func TestCallSteps(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","n":{"$type":"record","n":"u32"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"x":"n","s":"string","to":{"$type":"sink","of":"n"}},"result":"n"}}}`).Interface("i")
	g := new(importing)
	h := lazewasm.NewHost(g)
	g.run = func() (uint64, error) {
		// The iovec at 32 has the value at 16, which is the result too.
		g.mem = []byte{16: 12, 24: 7, 32: 16, 36: 12, 39: 0}
		if _, err := h.FdWrite(g.mem, lazewasm.FirstPort, 32, 1, 8); err != nil {
			return 0, err
		}
		g.mem[16] = 0
		g.held++
		return 32, nil
	}
	v := laze.View{Arena: laze.OpenArena([]byte{8: 7, 11: 0}), Offset: laze.Reserved}
	s := lazetest.Must(lazetest.Arena().NewString("nine byte"))
	// Each n takes 2 steps to check, and 1 to copy as an argument or a result. The arena of 12 bytes that the guest
	// writes to the sink takes 2 to copy. The text takes 3 and 2.
	const steps = 3*2 + 2 + 2 + 3 + 2
	for n := range uint64(steps + 1) {
		a := laze.NewArena(make([]byte, 100), n)
		_, err := laze.Call(t.Context(), a, h.Export(x), 0, []laze.Arg{v.Arg(), s.Arg(), {Stream: laze.ValuesFunc(func(laze.Arg) error { return nil })}})
		if n < steps && err != laze.ErrCostLimit || n == steps && err != nil || a.Steps() != 0 || g.held != 0 {
			t.Errorf("%d steps: %v, with %d steps left and %d regions held", n, err, a.Steps(), g.held)
		}
	}
}

// A guest that has no room for an argument stays usable. It may have none for an empty one too.
func TestCallNoRoom(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface","f":{"$type":"func","params":{"x":"string"}}}}`)
	x, _ := l.Interface("i")
	for _, s := range []string{"", "a"} {
		g := &guest{full: true}
		impl, a := lazewasm.NewHost(g).Export(x), lazetest.Arena()
		args := []laze.Arg{lazetest.Must(a.NewString(s)).Arg()}
		if _, err := laze.Call(context.Background(), a, impl, 0, args); err != laze.ErrTooLarge || g.calls != 0 {
			t.Errorf("%q: %v after %d calls", s, err, g.calls)
		}
		g.full = false
		if _, err := laze.Call(context.Background(), a, impl, 0, args); err != nil || g.held != 0 {
			t.Errorf("%q: the next call: %v, and %d regions held", s, err, g.held)
		}
	}
}

// An argument that the arena has no room to copy leaves the guest without a buffer of those before it.
func TestCallNoRoomToCopy(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","r":{"$type":"record","s":"string"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"s":"string","r":"r"}}}}`)
	x, _ := l.Interface("i")
	from := lazetest.Arena()
	r := lazetest.Must(from.New(8, 4))
	r.PutStr(0, lazetest.Must(from.NewString(strings.Repeat("a", 100))))
	g := new(guest)
	args := []laze.Arg{lazetest.Must(from.NewString("a")).Arg(), r.Arg()}
	for _, c := range []struct {
		size int
		want error
	}{{100, laze.ErrTooLarge}, {200, nil}} {
		a := laze.NewArena(make([]byte, c.size), 1<<24)
		if _, err := laze.Call(t.Context(), a, lazewasm.NewHost(g).Export(x), 0, args); err != c.want || g.held != 0 {
			t.Errorf("%d bytes: %v, and the guest holds %d regions", c.size, err, g.held)
		}
	}
}

// importing is a guest whose export runs run, and whose cabi_realloc runs realloc if it is set.
type importing struct {
	guest
	run, realloc func() (uint64, error)
}

func (g *importing) Func(ctx context.Context, x laze.Interface, member uint32, params []uint64) (uint64, error) {
	g.guest.Func(ctx, x, member, params)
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
	f func(a *laze.Arena, args []laze.Arg) (uint64, error)
}

func (h host) Interface() laze.Interface { return h.x }

func (h host) Run(_ context.Context, a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
	return h.f(a, args)
}

// The imports of a guest run in the arena of the call of its export, and leave nothing there. One that fails, or has no room there, stops the call with its error, and leaves the instance to later calls.
// One outside a call fails busy.
func TestImports(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface",
		"name":{"$type":"func","params":{"n":"u32","to":{"$type":"sink","of":"u8"}},"result":"string"},"n":{"$type":"func","result":"bool"}}}`).Interface("i")
	f, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","e":{"$type":"interface","run":{"$type":"func","params":{"s":"string","to":{"$type":"sink","of":"u8"}}}}}`).Interface("e")
	ctx := context.Background()
	g := new(importing)
	h := lazewasm.NewHost(g)
	gone := errors.New("gone")
	runs, writes, size, fails := 0, 0, 0, error(nil)
	name := host{x, func(a *laze.Arena, args []laze.Arg) (uint64, error) {
		runs++
		io.WriteString(args[1].Stream.(io.Writer), "x")
		s, err := a.NewString(strings.Repeat("n", size))
		return s.Arg().Bits, cmp.Or(fails, err)
	}}
	bad := host{x, func(*laze.Arena, []laze.Arg) (uint64, error) { runs++; return 2, fails }}
	inMemory := func() (uint64, error) { return h.Serve(ctx, name, 0, []uint64{0, lazewasm.FirstPort, 0}) }
	scalar := func() (uint64, error) { return h.Serve(ctx, bad, 1, nil) }
	g.mem = make([]byte, 8)
	a := laze.NewArena(make([]byte, 1<<10), 1<<20)
	call := func() error {
		to := writer(func() error { writes++; return nil })
		_, err := laze.Call(ctx, a, h.Export(f), 0, []laze.Arg{lazetest.Must(lazetest.Arena().NewString("a")).Arg(), {Stream: to}})
		return err
	}
	for _, c := range []struct {
		what  string
		serve func() (uint64, error)
		size  int
		fails error
		want  string
	}{
		{"a name", inMemory, 100, nil, "<nil>"},
		{"a name with no room", inMemory, 2000, nil, "too_large"},
		{"a name that fails", inMemory, 100, gone, "gone"},
		{"a scalar that fails", scalar, 0, laze.ErrCostLimit, laze.ErrCostLimit.Error()},
		{"a scalar that is not of its type", scalar, 0, nil, "call_failed: the result is not a value of its type"},
	} {
		size, fails, runs, writes = c.size, c.fails, 0, 0
		// The guest goes on after its import, to call it again.
		g.run = func() (uint64, error) {
			if r, err := c.serve(); r != 0 || err != nil {
				t.Errorf("%s: the guest got %d, %v", c.what, r, err)
			}
			return c.serve()
		}
		a.Reset()
		if err := call(); fmt.Sprint(err) != c.want || (err == nil) != (runs == 2) {
			t.Errorf("%s: %v after %d runs, want %s", c.what, err, runs, c.want)
		} else if err == nil && (writes != 2 || a.Len() != laze.Reserved) {
			t.Errorf("%s: %d writes, and the values end at %d", c.what, writes, a.Len())
		}
	}
	size, fails = 100, nil
	g.run, h = inMemory, lazewasm.NewHost(g)
	if _, err := inMemory(); err == nil || err.Error() != "busy" {
		t.Errorf("an import outside a call: %v", err)
	}
	g.realloc = inMemory
	if err := call(); err == nil || err.Error() != "busy" {
		t.Errorf("an import of cabi_realloc: %v", err)
	}
	g.realloc = nil
	if err := call(); err != nil {
		t.Errorf("the call after it: %v", err)
	}
}

// writer is a sink that takes each write if f does.
type writer func() error

func (f writer) Write(b []byte) (int, error) { return len(b), f() }

// Text passes as bytes anywhere in the guest's memory, both ways and to and from an import.
func TestText(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface","name":{"$type":"func","params":{"n":"string"},"result":"string"}}}`).Interface("i")
	f, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","e":{"$type":"interface","run":{"$type":"func","result":"string"}}}`).Interface("e")
	ctx := context.Background()
	g := new(importing)
	g.mem = make([]byte, 64)
	copy(g.mem[32:], "hello")
	binary.LittleEndian.PutUint32(g.mem[8:], 32)
	binary.LittleEndian.PutUint32(g.mem[12:], 5)
	h := lazewasm.NewHost(g)
	impl := host{x, func(a *laze.Arena, args []laze.Arg) (uint64, error) {
		s, err := a.NewString("got " + laze.String(args[0].List()).String())
		return s.Arg().Bits, err
	}}
	g.run = func() (uint64, error) {
		if _, err := h.Serve(ctx, impl, 0, []uint64{32, 5, 16}); err != nil {
			t.Error(err)
		}
		return 8, nil
	}
	a := lazetest.Arena()
	bits, err := laze.Call(ctx, a, h.Export(f), 0, []laze.Arg{})
	if got := laze.String(laze.Arg{Arena: a, Bits: bits}.List()).String(); err != nil || got != "hello" || string(g.sent) != "got hello" {
		t.Errorf("%v, the export gives %q and the guest got %q", err, got, g.sent)
	}
}

// What the caller's sink gets of a guest that passes it to an import is a value of its type. A guest that passes
// a sink of another type breaks the ABI, and the sink gets nothing.
func TestForwardedSink(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","names":{"$type":"record","a":"string","b":"string"},"nums":{"$type":"record","a":"u32","b":"u32","c":"u32","d":"u32"},
		"e":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"names"}}}},
		"same":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"names"}}}},
		"other":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"nums"}}}}}`)
	e, _ := l.Interface("e")
	a := lazetest.Arena()
	names, nums := lazetest.Must(a.New(16, 4)), lazetest.Must(a.New(16, 4))
	names.PutStr(0, lazetest.Must(a.NewString("Ada")))
	names.PutStr(8, lazetest.Must(a.NewString("Bob")))
	nums.PutU32(0, 1<<30)
	nums.PutU32(4, 100)
	for _, c := range []struct {
		name, want string
		v          laze.View
	}{
		{"same", "Ada Bob <nil>", names},
		{"other", " call_failed: a value that is not valid: out_of_bounds at offset 1073741824", nums},
	} {
		x, _ := l.Interface(c.name)
		g := new(importing)
		h := lazewasm.NewHost(g)
		put := host{x, func(_ *laze.Arena, args []laze.Arg) (uint64, error) {
			return 0, args[0].Stream.(laze.Values).Put(c.v.Arg())
		}}
		g.run = func() (uint64, error) { return h.Serve(t.Context(), put, 0, g.core) }
		got := ""
		sink := laze.ValuesFunc(func(x laze.Arg) error { v := x.View(); got = v.Str(0).String() + " " + v.Str(8).String(); return nil })
		_, err := laze.Call(t.Context(), lazetest.Arena(), h.Export(e), 0, []laze.Arg{{Stream: sink}})
		if got = fmt.Sprint(got, " ", err); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// An import that puts a value that is not valid to the sink of the call fails the call, and the guest works on.
func TestImportUsesSink(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","names":{"$type":"record","a":"string","b":"string"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"names"}}}}}`).Interface("i")
	values := lazetest.Arena()
	shared, apart := lazetest.Must(values.New(16, 4)), lazetest.Must(values.New(16, 4))
	ada := lazetest.Must(values.NewString("Ada"))
	shared.PutStr(0, ada)
	shared.PutStr(8, ada)
	apart.PutStr(0, ada)
	g := new(importing)
	h := lazewasm.NewHost(g)
	for _, c := range []struct {
		v     laze.View
		error string
		puts  int
	}{
		{shared, "call_failed: a value that is not valid: overlap at offset 40", 0},
		{apart, "<nil>", 1},
	} {
		put := host{x, func(_ *laze.Arena, args []laze.Arg) (uint64, error) {
			args[0].Stream.(laze.Values).Put(c.v.Arg())
			return 0, nil
		}}
		g.run = func() (uint64, error) { return h.Serve(t.Context(), put, 0, g.core) }
		puts := 0
		sink := laze.ValuesFunc(func(laze.Arg) error { puts++; return nil })
		_, err := laze.Call(t.Context(), lazetest.Arena(), h.Export(x), 0, []laze.Arg{{Stream: sink}})
		if fmt.Sprint(err) != c.error || puts != c.puts {
			t.Errorf("%v after %d puts, want %s after %d", err, puts, c.error, c.puts)
		}
	}
}

// A guest that writes to a sink after its caller put a value to it that is not valid is refused, and works on.
func TestSinkOfFailedCall(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","r":{"$type":"record","b":"bool"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"r"}}}}}`).Interface("i")
	g := new(importing)
	h := lazewasm.NewHost(g)
	// The iovec at 0 has the 9 bytes of a value at 8.
	g.mem = []byte{0: 8, 4: 9, 8: 9, 16: 1, 20: 0}
	g.run = func() (uint64, error) {
		_, err := h.FdWrite(g.mem, lazewasm.FirstPort, 0, 1, 17)
		return 0, err
	}
	bad := laze.View{Arena: laze.OpenArena([]byte{laze.Reserved: 2}), Offset: laze.Reserved}
	caller := host{x, func(a *laze.Arena, args []laze.Arg) (uint64, error) {
		args[0].Stream.(laze.Values).Put(bad.Arg())
		_, err := laze.Call(t.Context(), a, h.Export(x), 0, args)
		return 0, err
	}}
	values := 0
	sink := []laze.Arg{{Stream: laze.ValuesFunc(func(laze.Arg) error { values++; return nil })}}
	if _, err := laze.Call(t.Context(), lazetest.Arena(), caller, 0, sink); err == nil || values != 0 {
		t.Errorf("%v, and the sink got %d values", err, values)
	}
	if _, err := laze.Call(t.Context(), lazetest.Arena(), h.Export(x), 0, sink); err != nil || values != 1 {
		t.Errorf("the next call: %v, and the sink got %d values", err, values)
	}
}

// A guest writes a value of each kind to a sink of it, and the host gets it only if it is valid.
func TestSinkOfEachKind(t *testing.T) {
	const reserved = "0000000000000000"
	for _, c := range []struct{ of, value, want string }{
		{`"string"`, "1000000002000000" + "6869", `"hi"`},
		{`{"$type":"list","of":"u16"}`, "1000000002000000" + "01000200", `[1,2]`},
		{`{"$type":"box","of":"u8"}`, "0c000000" + "07", `7`},
		{`"s16"`, "feff", `-2`},
		{`{"$type":"enum","cases":["on","off"]}`, "01", `"off"`},
		{`{"$type":"enum","cases":["on","off"]}`, "02", "bad_discriminant at offset 0"},
		{`"string"`, "0000004000000000", "out_of_bounds at offset 1073741824"},
		{`"string"`, "10000000", "out_of_bounds at offset 8"},
		{`{"$type":"box","of":"u8"}`, "00000000", "null_box at offset 8"},
	} {
		l := link(t, `{"$schema":"laze:schema","$package":"example:case",
			"t":`+c.of+`,"i":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"t"}}}}}`)
		x, _ := l.Interface("i")
		of, _ := l.Lookup("t")
		g := new(importing)
		h := lazewasm.NewHost(g)
		g.run = func() (uint64, error) {
			// The iovec at 0 has the value at 12, whose first 4 bytes hold its length.
			b := lazetest.Unhex(t, reserved+c.value)
			binary.LittleEndian.PutUint32(b, uint32(len(b)))
			g.mem = append(binary.LittleEndian.AppendUint32([]byte{12, 0, 0, 0}, uint32(len(b))), 0, 0, 0, 0)
			g.mem = append(g.mem, b...)
			_, err := h.FdWrite(g.mem, lazewasm.FirstPort, 0, 1, 8)
			return 0, err
		}
		got := ""
		sink := laze.ValuesFunc(func(x laze.Arg) error { got = lazetest.Must(lazetest.JSON(laze.Value{Type: of, Arg: x})); return nil })
		_, err := laze.Call(t.Context(), lazetest.Arena(), h.Export(x), 0, []laze.Arg{{Stream: sink}})
		if err != nil {
			got = strings.TrimPrefix(err.Error(), "call_failed: a value that is not valid: ")
		}
		if got != c.want {
			t.Errorf("%s of %s: %s, want %s", c.of, c.value, got, c.want)
		}
	}
}

// What a guest gets when the host frees a region, once the export has returned: EBADF for an fd of the call,
// and busy for an import.
func TestCallsWhileFreeing(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface",
		"f":{"$type":"func","params":{"s":"string","to":{"$type":"sink","of":"u8"}}}}}`).Interface("i")
	g := &importing{run: func() (uint64, error) { return 0, nil }}
	// An iovec at 8 of the 4 bytes at 0.
	g.mem = make([]byte, 32)
	binary.LittleEndian.PutUint32(g.mem[12:], 4)
	h := lazewasm.NewHost(g)
	a := lazetest.Arena()
	var out strings.Builder
	call := func() error {
		_, err := laze.Call(t.Context(), a, h.Export(x), 0, []laze.Arg{lazetest.Must(a.NewString("late")).Arg(), {Stream: &out}})
		return err
	}
	g.realloc = func() (uint64, error) {
		if g.held == 0 {
			return 0, nil
		}
		if errno, err := h.FdWrite(g.mem, lazewasm.FirstPort, 8, 1, 16); errno != 8 || err != nil {
			t.Errorf("a write of an fd: errno %d, %v", errno, err)
		}
		return 0, nil
	}
	if err := call(); err != nil || out.Len() != 0 {
		t.Errorf("%v, and the sink got %q", err, &out)
	}
	g.realloc = func() (uint64, error) {
		if g.held == 0 {
			return 0, nil
		}
		// No code of the import runs.
		return h.Serve(t.Context(), struct{ laze.Implementation }{}, 0, nil)
	}
	if err := call(); err == nil || err.Error() != "busy" {
		t.Errorf("an import: %v", err)
	}
}

// Code of a sink that appends to the bytes it is given does not write over the guest's memory.
func TestWriterAppends(t *testing.T) {
	mem := []byte("\x0a\x00\x00\x00\x05\x00\x00\x00a guest's memory")
	w := writerFunc(func(b []byte) (int, error) {
		if string(b) != "guest" {
			t.Errorf("a write of %q", b)
		}
		return len(append(b, "XXX"...)) - 3, nil
	})
	if errno, err := lazewasm.ServeWrite(w, mem, 0, 1, 0); errno != 0 || err != nil || string(mem[8:]) != "a guest's memory" {
		t.Errorf("errno %d, %v, and the memory is %q", errno, err, mem)
	}
}

// A sink that panics breaks the instance, and not the arena.
func TestSinkPanics(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","r":{"$type":"record","s":{"$type":"list","of":"u32"}},
		"e":{"$type":"interface","f":{"$type":"func","params":{"a":{"$type":"sink","of":"u8"},"b":{"$type":"sink","of":"r"},"c":{"$type":"sink","of":"r"},"d":{"$type":"sink","of":"r"}},"result":"r"}}}`)
	e, _ := l.Interface("e")
	r, _ := l.Lookup("r")
	ctx := context.Background()
	// The value is at 16, its pair at 8, and what the guest writes at 0, by its pair at 24_100.
	a := lazetest.Arena()
	lazetest.Must(r.New(a))
	numbers := lazetest.Must(a.NewList(5000, 4, 4))
	v := laze.View{Arena: a, Offset: laze.Reserved}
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
		for range 10 {
			if errno, err := h.FdWrite(mem, lazewasm.FirstPort, 24_100, 1, 24_108); errno != 0 || err != nil {
				return 0, errors.New("a write fails")
			}
		}
		g.held++
		return 8, nil
	}
	in := laze.NewArena(make([]byte, 24_000), 1<<20)
	panics := false
	sink := writerFunc(func(b []byte) (int, error) {
		if panics {
			panic("a bug")
		}
		return len(b), nil
	})
	call := func() (laze.View, error) {
		bits, err := laze.Call(ctx, in, h.Export(e), 0, []laze.Arg{{Stream: sink}, {}, {}, {}})
		return laze.View{Arena: in, Offset: uint32(bits)}, err
	}
	out, err := call()
	if err != nil {
		t.Fatal(err)
	}
	if n := out.List(0).Len(); n != 5000 {
		t.Errorf("a result of %d numbers", n)
	}
	in.Reset()
	func() {
		defer func() { recover() }()
		panics = true
		call()
	}()
	panics = false
	if _, err := in.NewBytes(make([]byte, 24_000-laze.Reserved)); err != nil {
		t.Errorf("the arena after a panic: %v", err)
	}
	in.Reset()
	if _, err := call(); err == nil || err.Error() != "call_failed: the instance is broken: a call of it panicked" {
		t.Errorf("a call after a panic: %v", err)
	}
}

type writerFunc func(b []byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// A guest may be inside the values of several sinks at once, for any number of values. An error of a sink's own code
// does not break the instance, whatever it is.
func TestSinksOfValues(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","n":{"$type":"record","n":"u32"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"a":{"$type":"sink","of":"n"},"b":{"$type":"sink","of":"n"}}}}}`).Interface("i")
	const values = 200
	var written []byte
	for i := range uint32(values) {
		written = append(written, 12, 0, 0, 0, 0, 0, 0, 0)
		written = binary.LittleEndian.AppendUint32(written, i)
	}
	g := new(importing)
	h := lazewasm.NewHost(g)
	// The iovec at 0 has the bytes at 16.
	g.mem = make([]byte, 32)
	g.mem[0] = 16
	write := func(port uint32, from, to int) {
		g.mem[4] = byte(copy(g.mem[16:], written[max(from, 0):min(to, len(written))]))
		if errno, err := h.FdWrite(g.mem, lazewasm.FirstPort+port, 0, 1, 8); errno != 0 || err != nil {
			t.Fatalf("a write to sink %d from byte %d: errno %d, %v", port, from, errno, err)
		}
	}
	g.run = func() (uint64, error) {
		for i := range values + 1 {
			write(0, 12*i-6, 12*i+6)
			write(1, 12*i-3, 12*i+9)
		}
		return 0, nil
	}
	var got [2][]uint32
	args := make([]laze.Arg, 2)
	for i := range args {
		args[i].Stream = laze.ValuesFunc(func(x laze.Arg) error { got[i] = append(got[i], x.View().U32(0)); return nil })
	}
	a := laze.NewArena(make([]byte, 100), 1<<24)
	if _, err := laze.Call(t.Context(), a, h.Export(x), 0, args); err != nil {
		t.Fatal(err)
	}
	for port, ns := range got {
		for i, n := range ns {
			if n != uint32(i) {
				t.Fatalf("value %d of sink %d is %d", i, port, n)
			}
		}
		if len(ns) != values {
			t.Errorf("sink %d got %d values", port, len(ns))
		}
	}
	own := &laze.CallError{Code: "call_failed", Message: "the sink's own"}
	args[0].Stream = laze.ValuesFunc(func(laze.Arg) error { return own })
	g.run = func() (uint64, error) {
		g.mem[4] = byte(copy(g.mem[16:], written[:12]))
		if errno, err := h.FdWrite(g.mem, lazewasm.FirstPort, 0, 1, 8); errno != 29 || err != nil {
			t.Errorf("a refused write: errno %d, %v", errno, err)
		}
		return 0, nil
	}
	for range 2 {
		if _, err := laze.Call(t.Context(), a, h.Export(x), 0, args); err == nil || !errors.Is(err, own) || err.Error() != "refused: call_failed: the sink's own" {
			t.Errorf("%v", err)
		}
	}
}

// A guest that is refused may give 0 for a result in memory. The host then reads no pair and frees nothing, and
// the instance takes later calls.
func TestRefusedResult(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"u8"}},"result":"string"}}}`).Interface("i")
	g := new(importing)
	h := lazewasm.NewHost(g)
	g.run = func() (uint64, error) {
		// The iovec at 0 would pass as the pair of a result.
		g.mem = []byte{0: 16, 4: 1, 16: 'x'}
		if errno, err := h.FdWrite(g.mem, lazewasm.FirstPort, 0, 1, 8); errno != 29 || err != nil {
			t.Errorf("a refused write: errno %d, %v", errno, err)
		}
		return 0, nil
	}
	gone := errors.New("gone")
	sink := writerFunc(func([]byte) (int, error) { return 0, gone })
	for range 2 {
		_, err := laze.Call(t.Context(), lazetest.Arena(), h.Export(x), 0, []laze.Arg{{Stream: sink}})
		if !errors.Is(err, gone) || g.held != 0 {
			t.Errorf("%v, and the guest holds %d regions", err, g.held)
		}
	}
}

// Code that is 32 calls deep writes to the sink of the first call, through however many guests the sink was passed.
func TestDepthOfWrite(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"u8"}}}}}`).Interface("i")
	for _, c := range []struct {
		guests, writes int
		want           error
	}{{31, 1, nil}, {32, 0, laze.ErrTooLarge}} {
		var next laze.Implementation = host{x, func(_ *laze.Arena, args []laze.Arg) (uint64, error) {
			_, err := io.WriteString(args[0].Stream.(io.Writer), "x")
			return 0, err
		}}
		for range c.guests {
			g, impl := new(importing), next
			h := lazewasm.NewHost(g)
			g.run = func() (uint64, error) { return h.Serve(t.Context(), impl, 0, g.core) }
			next = h.Export(x)
		}
		writes := 0
		sink := writer(func() error { writes++; return nil })
		if _, err := laze.Call(t.Context(), lazetest.Arena(), next, 0, []laze.Arg{{Stream: sink}}); err != c.want || writes != c.writes {
			t.Errorf("%d guests: %v after %d writes", c.guests, err, writes)
		}
	}
}

// Goroutines share a host. Each call gives its own result, or busy.
func TestSharedHost(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface",
		"f":{"$type":"func","params":{"s":"string","to":{"$type":"sink","of":"u8"}},"result":"string"}}}`).Interface("i")
	g := new(importing)
	g.mem = make([]byte, 16)
	h := lazewasm.NewHost(g)
	// The guest writes its argument to its sink, and gives it back.
	g.run = func() (uint64, error) {
		binary.LittleEndian.PutUint32(g.mem, uint32(g.core[0]))
		binary.LittleEndian.PutUint32(g.mem[4:], uint32(g.core[1]))
		_, err := h.FdWrite(g.mem, uint32(g.core[2]), 0, 1, 8)
		return 0, err
	}
	var wg sync.WaitGroup
	for n := range 8 {
		wg.Go(func() {
			a := laze.NewArena(make([]byte, 1<<10), 1<<24)
			want := strings.Repeat(string(rune('a'+n)), 10)
			for range 200 {
				a.Reset()
				var out strings.Builder
				bits, err := laze.Call(t.Context(), a, h.Export(x), 0, []laze.Arg{lazetest.Must(a.NewString(want)).Arg(), {Stream: &out}})
				if err != nil && err.Error() == "busy" {
					continue
				}
				if err != nil || string(laze.Arg{Arena: a, Bits: bits}.List().Bytes()) != want || out.String() != want {
					t.Errorf("%v, and the sink got %q", err, &out)
				}
			}
		})
	}
	wg.Wait()
}
