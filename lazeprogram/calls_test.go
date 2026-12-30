package lazeprogram_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// The renders of a chain of sets, each calling the next, share the max of one work arena. So the
// longest text each can pass on is a share of it, the same in a new arena as in one that rendered
// before, and all their buffers, as they grow, take a few times the max.
func TestNestedSetsShareOneMax(t *testing.T) {
	const sets = 16
	const most = 1 << 20
	docs := map[string][]byte{}
	for i := range sets {
		uses, imports := "", ""
		if i+1 < sets {
			uses, imports = fmt.Sprintf(`"$use":{"n":"example:p%d"},`, i+1), `"imports":["n.i"],`
		}
		docs[fmt.Sprintf("example:p%d", i)] = []byte(fmt.Sprintf(`{"$schema":"laze:schema","$package":"example:p%d",%s"i":{"$type":"interface","f":{"$type":"func","params":{"x":{"$type":"list","of":"string"},"out":{"$type":"sink","of":"u8"}}}},"w":{"$type":"world",%s"exports":["i"]}}`, i, uses, imports))
	}
	ctx := context.Background()
	var next *lazeprogram.Export
	for i := sets - 1; i >= 0; i-- {
		src := "{% define f %}{{ size(x[0]) }}{% end %}"
		var impls []laze.Implementation
		if next != nil {
			src = "{% define f %}{{ n.i.f([x[0] + 'y']) }}{% end %}"
			impls = append(impls, next)
		}
		_, set := loadSet(t, docs, string(docs[fmt.Sprintf("example:p%d", i)]), src)
		in, err := lazeprogram.Instantiate(ctx, set, impls...)
		if err != nil {
			t.Fatal(err)
		}
		next, _ = in.Export("i")
	}
	list := next.Interface().ParamType(0, 0)
	fits := func(work *laze.Arena, n int) bool {
		var x laze.Arena
		v, err := new(lazejson.Codec).Unmarshal(list, []byte(`["`+strings.Repeat("x", n)+`"]`), &x)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		switch err := next.Render(ctx, work, 0, []laze.Arg{{Kind: laze.ArgList, List: v.View.List(0)}, {Kind: laze.ArgSink, Sink: &out}}); {
		case errors.Is(err, laze.ErrTooLarge):
			return false
		case err != nil:
			t.Fatalf("%d: %v", n, err)
		}
		// Each set but the last adds a byte.
		if out.String() != strconv.Itoa(n+sets-1) {
			t.Fatalf("%d: %q", n, &out)
		}
		return true
	}
	warm := laze.MakeArena(nil, most)
	var stats runtime.MemStats
	var sizes []int
	for k := 1; k < 60; k++ {
		sizes = append(sizes, k*1000)
	}
	for k := len(sizes) - 1; k >= 0; k-- {
		sizes = append(sizes, sizes[k])
	}
	// Each set but the last holds the text twice: as it built it and in the argument it wrote.
	share := most / (2 * (sets - 1))
	for _, n := range sizes {
		runtime.ReadMemStats(&stats)
		before := stats.TotalAlloc
		work := laze.MakeArena(nil, most)
		fresh := fits(&work, n)
		runtime.ReadMemStats(&stats)
		// A buffer that grows moves to a new one, and the collector frees the old.
		if took := stats.TotalAlloc - before; took >= 7*most {
			t.Errorf("%d bytes take %d", n, took)
		}
		if got := fits(&warm, n); got != fresh {
			t.Errorf("%d bytes fit %v in an arena that rendered before, %v in a new one", n, got, fresh)
		}
		if fresh != (n < share) {
			t.Errorf("%d bytes fit %v, share %d", n, fresh, share)
		}
	}
}

// loadSet compiles the text source src as a set of the package of doc, which uses the documents docs,
// and loads it.
func loadSet(t testing.TB, docs map[string][]byte, doc, src string) (*laze.Linked, *lazeprogram.Set) {
	t.Helper()
	l, err := lazetest.Build(doc, func(name string) ([]byte, error) { return docs[name], nil })
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := lazeschema.CompileSet(lazeschema.Text, l, []lazeschema.Source{{Label: "s.tmpl", Text: src}})
	if err != nil {
		t.Fatal(err)
	}
	set, err := lazeprogram.LoadSet(file, l)
	if err != nil {
		t.Fatal(err)
	}
	return l, set
}

// answer is host code that runs the members of an interface.
type answer func(member uint32, args []laze.Arg, call *laze.Call) (uint64, error)

// fn is an implementation whose calls answer gives.
type fn struct {
	iface laze.Interface
	answer
}

func (f *fn) Interface() laze.Interface { return f.iface }

func (f *fn) Height() uint32 { return 0 }

func (f *fn) Call(_ context.Context, member uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
	return f.answer(member, args, call)
}

// exportMain compiles a set of the package example:set, which declares decls beside an interface page
// with a func main, and a world that imports the interface h and exports page. Its one source defines
// main as body. It returns page, with h implemented by answer.
func exportMain(t testing.TB, decls, body string, answer answer) (*lazeprogram.Export, error) {
	t.Helper()
	doc := `{"$schema":"laze:schema","$package":"example:set",` + decls + `,"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}\n"+body+"{% end %}")
	h, _ := pkg.Interface("h")
	in, err := lazeprogram.Instantiate(context.Background(), set, &fn{h, answer})
	if err != nil {
		return nil, err
	}
	e, _ := in.Export("page")
	return e, nil
}

// renderMain renders the func main of exportMain to out in work.
func renderMain(t *testing.T, decls, body string, answer answer, work *laze.Arena, out io.Writer) error {
	t.Helper()
	e, err := exportMain(t, decls, body, answer)
	if err != nil {
		return err
	}
	return e.Render(context.Background(), work, 0, []laze.Arg{{Kind: laze.ArgSink, Sink: out}})
}

// A page of text renders in a work arena of a small max, whatever values the arena has.
func TestTextInSmallArena(t *testing.T) {
	_, set := loadSet(t, nil, `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`, "{% define main %}hello{% end %}")
	in, err := lazeprogram.Instantiate(context.Background(), set)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	for size := uint32(64); size < 1<<16; size += 8 {
		for _, values := range []uint32{0, 1, size - 40} {
			var out strings.Builder
			work := laze.MakeArena(nil, size)
			if values > 0 {
				lazetest.Must(work.New(values, 1))
			}
			if err := e.Render(context.Background(), &work, 0, []laze.Arg{{Kind: laze.ArgSink, Sink: &out}}); err != nil || out.String() != "hello" {
				t.Fatalf("a max of %d with values of %d: %q, %v", size, values, &out, err)
			}
		}
	}
}

// An argument with no room in the work arena stops the render too_large before host code runs.
func TestArgumentWithoutRoomStops(t *testing.T) {
	decls := `"strs":{"$type":"list","of":"string"},"h":{"$type":"interface","f":{"$type":"func","params":{"x":"strs"},"result":"u32"}}`
	called := false
	answer := func(uint32, []laze.Arg, *laze.Call) (uint64, error) {
		called = true
		return 0, nil
	}
	long := `"` + strings.Repeat("b", 20_000) + `"`
	body := "{{ h.f([" + strings.Repeat(long+",", 3) + long + "]) }}"
	var got strings.Builder
	if err := renderMain(t, decls, body, answer, new(laze.Arena), &got); got.String() != "0" || err != nil || !called {
		t.Fatalf("%q, %v, called %v", &got, err, called)
	}
	called = false
	work := laze.MakeArena(nil, 60_000)
	if err := renderMain(t, decls, body, answer, &work, io.Discard); !errors.Is(err, laze.ErrTooLarge) || called {
		t.Errorf("%v, called %v", err, called)
	}
}

// Host code that appends to an argument writes over nothing: not the set's constants, which every later
// render reads, nor the argument beside it.
func TestHostCodeAppends(t *testing.T) {
	decls := `"bytes":{"$type":"list","of":"u8"},"h":{"$type":"interface","s":{"$type":"func","params":{"s":"string"},"result":"bool"},"b":{"$type":"func","params":{"b":"bytes","c":"bytes"},"result":"u32"}}`
	e, err := exportMain(t, decls, "{{ h.s('a constant') ? 1 : 0 }}{{ h.b([1u, 2u], [3u]) }} and text", func(member uint32, args []laze.Arg, _ *laze.Call) (uint64, error) {
		_ = append(args[0].Bytes, "XXXXXXXXXXXXXXXXXXXXXXXX"...)
		if member == 1 {
			return uint64(args[1].Bytes[0]), nil
		}
		return 1, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		var out strings.Builder
		if err := e.Render(context.Background(), new(laze.Arena), 0, []laze.Arg{{Kind: laze.ArgSink, Sink: &out}}); err != nil || out.String() != "13 and text" {
			t.Errorf("%q, %v", &out, err)
		}
	}
}

// A string builtin on a long string allocates nothing in an arena that has rendered before.
func TestStringBuiltinAllocs(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"x":"string","out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`
	_, set := loadSet(t, nil, doc, "{% define main %}{{ strings.quote(x.upperAscii().replace('A', 'bé')).trim().split('b').join('c').substring(9) }}{% end %}")
	in, err := lazeprogram.Instantiate(context.Background(), set)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	var work laze.Arena
	args := []laze.Arg{{Kind: laze.ArgText, Bytes: bytes.Repeat([]byte("a"), 1000)}, {Kind: laze.ArgSink, Sink: io.Discard}}
	if n := testing.AllocsPerRun(10, func() {
		if err := e.Render(context.Background(), &work, 0, args); err != nil {
			t.Fatal(err)
		}
	}); n > 0 {
		t.Errorf("%v allocations", n)
	}
}

// Text that is not UTF-8 is not a string argument. A render that took it would write bytes that an
// earlier render left in the work arena.
func TestTextArgumentNotUTF8(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"x":"string","out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`
	_, set := loadSet(t, nil, doc, "{% define main %}{{ strings.quote(x) }}{% end %}")
	in, err := lazeprogram.Instantiate(context.Background(), set)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	var out strings.Builder
	args := []laze.Arg{{Kind: laze.ArgText, Bytes: []byte("\xff\xff")}, {Kind: laze.ArgSink, Sink: &out}}
	want := "page.main's argument x: text that is not UTF-8"
	if err := e.Render(context.Background(), new(laze.Arena), 0, args); err == nil || err.Error() != want || out.Len() != 0 {
		t.Errorf("render: %v after %q, want %s", err, &out, want)
	}
	want = "call_failed: an argument is not valid: text that is not UTF-8"
	if err := e.Interface().CheckArgs(0, args, new(laze.Arena)); err == nil || err.Error() != want {
		t.Errorf("CheckArgs: %v, want %s", err, want)
	}
}

// A result that is not a value of its type fails its call.
func TestInvalidResults(t *testing.T) {
	decls := `"h":{"$type":"interface","b":{"$type":"func","result":"bool"},"s":{"$type":"func","result":"string"},"l":{"$type":"func","result":{"$type":"list","of":"s64"}},"f":{"$type":"func","result":"rights"}},"rights":{"$type":"flags","flags":["on"]}`
	// A bool of 2, flags with a bit past the last, and a string and a list of which nothing is written. The reset arena holds no
	// bytes, so the first it lacks are at 0.
	answer := func(_ uint32, _ []laze.Arg, call *laze.Call) (uint64, error) {
		call.Out.Reset()
		return 2, nil
	}
	for _, c := range []struct{ call, want string }{
		{"h.b() ? 1 : 2", "2:4: call_failed: h.b: its result is not a value of its type"},
		{"h.s()", "2:4: call_failed: h.s: its result is not valid: out_of_bounds at offset 0"},
		{"size(h.l())", "2:9: call_failed: h.l: its result is not valid: out_of_bounds at offset 0"},
		{"h.f().on ? 1 : 2", "2:4: call_failed: h.f: its result is not valid: bad_flags at offset 8"},
	} {
		err := renderMain(t, decls, "{{ "+c.call+" }}", answer, new(laze.Arena), io.Discard)
		if err == nil || err.Error() != "s.tmpl:"+c.want {
			t.Errorf("%s: %v, want %s", c.call, err, c.want)
		}
	}
	// A value whose bits are no value of its type fails the instance.
	err := renderMain(t, `"h":{"$type":"interface","v":"bool"}`, "{{ h.v ? 1 : 2 }}", answer, new(laze.Arena), io.Discard)
	if want := "the value h.v: call_failed: it is not a value of its type"; err == nil || err.Error() != want {
		t.Errorf("%v, want %s", err, want)
	}
}

// The error of host code is found in that of the render, and of Instantiate for a value.
func TestHostErrors(t *testing.T) {
	gone := errors.New("gone")
	for _, c := range []struct{ member, expr, want string }{
		{`{"$type":"func","result":"bool"}`, "h.f()", "s.tmpl:2:4: call_failed: h.f: gone"},
		{`"bool"`, "h.f", "the value h.f: call_failed: gone"},
	} {
		err := renderMain(t, `"h":{"$type":"interface","f":`+c.member+`}`, "{{ "+c.expr+" ? 1 : 0 }}", func(uint32, []laze.Arg, *laze.Call) (uint64, error) {
			return 0, gone
		}, new(laze.Arena), io.Discard)
		if !errors.Is(err, gone) || err.Error() != c.want {
			t.Errorf("%v, which holds the host's error: %v, want %s", err, errors.Is(err, gone), c.want)
		}
	}
}

// A host whose result does not fit the arena it writes in fails with ErrTooLarge, which stops the
// render too_large.
func TestResultWithoutRoomStops(t *testing.T) {
	decls := `"strs":{"$type":"list","of":"string"},"h":{"$type":"interface","f":{"$type":"func","result":"strs"}}`
	answer := func(_ uint32, _ []laze.Arg, call *laze.Call) (uint64, error) {
		v, err := call.Out.New(8, 4)
		if err != nil {
			return 0, err
		}
		l, err := call.Out.NewList(2, 8, 4)
		if err != nil {
			return 0, err
		}
		v.PutList(0, l)
		for i, x := range []string{"a", strings.Repeat("b", 100_000)} {
			s, err := call.Out.NewString(x)
			if err != nil {
				return 0, err
			}
			l.Index(uint32(i), 8).PutStr(0, s)
		}
		return 0, nil
	}
	var got strings.Builder
	if err := renderMain(t, decls, "{{ size(h.f()[1]) }}", answer, new(laze.Arena), &got); got.String() != "100000" || err != nil {
		t.Fatalf("%q, %v", &got, err)
	}
	work := laze.MakeArena(nil, 60_000)
	if err := renderMain(t, decls, "{{ size(h.f()[1]) }}", answer, &work, io.Discard); !errors.Is(err, laze.ErrTooLarge) {
		t.Fatal(err)
	}
}

// chain loads the set example:ui, whose func pad is {% define pad %}pad{% end %}, and one that imports it
// whose func main is body, and returns the export of the second.
func chain(t *testing.T, pad, body string) *lazeprogram.Export {
	t.Helper()
	docs := map[string][]byte{
		"example:ui": []byte(`{"$schema":"laze:schema","$package":"example:ui","ui":{"$type":"interface","pad":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"w":{"$type":"world","exports":["ui"]}}`),
	}
	top := `{"$schema":"laze:schema","$package":"example:top","$use":{"ui":"example:ui"},"top":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"w":{"$type":"world","imports":["ui.ui"],"exports":["top"]}}`
	load := func(doc, src, name string, impls ...laze.Implementation) *lazeprogram.Export {
		_, set := loadSet(t, docs, doc, src)
		in, err := lazeprogram.Instantiate(context.Background(), set, impls...)
		if err != nil {
			t.Fatal(err)
		}
		e, _ := in.Export(name)
		return e
	}
	ui := load(string(docs["example:ui"]), "{% define pad %}"+pad+"{% end %}", "ui")
	return load(top, "{% define main %}"+body+"{% end %}", "top", ui)
}

// A call whose output is a value spends its caller's bytes, and past them stops it with memory_limit. A
// streamed call spends none, and past the output limit stops its caller at the call.
func TestExportsSpendTheirCallersLimits(t *testing.T) {
	ctx := context.Background()
	render := func(e *lazeprogram.Export, bytes uint64, output uint32) (string, error) {
		l := laze.Limits{Steps: 1 << 30, Bytes: bytes, Output: output, Depth: 64}
		var out strings.Builder
		err := lazeprogram.RenderOptions{Limits: &l}.Render(ctx, e, new(laze.Arena), 0, []laze.Arg{{Kind: laze.ArgSink, Sink: &out}})
		return out.String(), err
	}
	// The value takes 8 bytes and its own.
	value := chain(t, "xxxx", "{{ size(ui.ui.pad()) }}")
	for bytes := uint64(0); bytes <= 12; bytes++ {
		switch out, err := render(value, bytes, 1<<20); {
		case bytes == 12 && (err != nil || out != "4"):
			t.Errorf("%d bytes: %q, %v", bytes, out, err)
		case bytes < 12 && (err == nil || err.Error() != "s.tmpl:1:21: memory_limit"):
			t.Errorf("%d bytes: %v, want memory_limit", bytes, err)
		}
	}
	streamed := chain(t, "xxxx", "a{{ ui.ui.pad() }}")
	if out, err := render(streamed, 0, 5); out != "axxxx" || err != nil {
		t.Errorf("%q, %v", out, err)
	}
	if _, err := render(streamed, 0, 4); err == nil || err.Error() != "s.tmpl:1:22: the output is larger than 4 bytes" {
		t.Errorf("%v", err)
	}
}

// high is an implementation of a height.
type high struct {
	fn
	height uint32
}

func (h *high) Height() uint32 { return h.height }

// An instance is at most 16 high. A client, which adds no height, binds to the exports of any.
func TestInstanceHeight(t *testing.T) {
	pkg, set := loadSet(t, nil, `{"$schema":"laze:schema","$package":"example:set","h":{"$type":"interface","f":{"$type":"func","result":"u32"}},"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","imports":["h"],"exports":["page"]}}`, "{% define main %}{{ h.f() }}{% end %}")
	x, _ := pkg.Interface("h")
	top := &high{fn{iface: x}, laze.MaxHeight}
	if _, err := laze.Bind([]laze.Need{{Interface: x, Members: []uint32{0}}}, []laze.Implementation{top}); err != nil {
		t.Error(err)
	}
	if _, err := lazeprogram.Instantiate(context.Background(), set, top); err == nil || err.Error() != "instance_height: example:set h" {
		t.Errorf("an instance above one of %d: %v", top.height, err)
	}
	top.height--
	if _, err := lazeprogram.Instantiate(context.Background(), set, top); err != nil {
		t.Error(err)
	}
}

// Each call has all of its limits, those for untrusted values if it has none, so a Call is used again. One
// step less than a call spends stops it, with its place.
func TestCallLimits(t *testing.T) {
	e := chain(t, "xxxx", "{{ size(ui.ui.pad()) }}")
	var out laze.Arena
	call := laze.Call{Out: &out}
	render := func() error {
		call.Reset()
		args := call.Args(1)
		args[0] = laze.Arg{Kind: laze.ArgSink, Sink: io.Discard}
		_, err := e.Call(context.Background(), 0, args, &call)
		return err
	}
	if err := render(); err != nil {
		t.Fatal(err)
	}
	spent := call.Spent
	limits := laze.UntrustedLimits(0)
	limits.Steps = spent.Steps
	call.Limits = &limits
	for range 2 {
		if err := render(); err != nil || call.Spent != spent || spent.Steps == 0 {
			t.Fatalf("%v, spent %v, want %v", err, call.Spent, spent)
		}
	}
	limits.Steps--
	var limit laze.Limit
	var re *lazeprogram.RenderError
	if err := render(); !errors.As(err, &limit) || limit != laze.CostLimit || !errors.As(err, &re) || re.Line != 1 || err.Error() != "cost_limit" {
		t.Errorf("%v", err)
	}
}

// failing is a sink that takes n writes and refuses the next with err.
type failing struct {
	n   int
	err error
}

func (f *failing) Write(b []byte) (int, error) {
	if f.n == 0 {
		return 0, f.err
	}
	f.n--
	return len(b), nil
}

// A sink that fails ends the render with its error, from the render's own write and from one of a set it
// calls.
func TestSinkErrorEndsRender(t *testing.T) {
	want := errors.New("the client is gone")
	e := chain(t, "xxxx", "a{{ ui.ui.pad() }}b")
	for n := range 4 {
		err := e.Render(context.Background(), new(laze.Arena), 0, []laze.Arg{{Kind: laze.ArgSink, Sink: &failing{n, want}}})
		if n < 3 && err != want || n == 3 && err != nil {
			t.Errorf("after %d writes: %v", n, err)
		}
	}
}

// longest is a sink that keeps the length of the longest write.
type longest int

func (l *longest) Write(b []byte) (int, error) {
	*l = max(*l, longest(len(b)))
	return len(b), nil
}

// What host code writes at once reaches the render's sink in writes of at most Chunk bytes.
func TestCallWritesChunks(t *testing.T) {
	var most longest
	err := renderMain(t, `"h":{"$type":"interface","f":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}}`, "{{ h.f() }}", func(_ uint32, args []laze.Arg, _ *laze.Call) (uint64, error) {
		n, err := args[0].Sink.Write(make([]byte, 100_000))
		if n != 100_000 {
			t.Errorf("wrote %d bytes", n)
		}
		return 0, err
	}, new(laze.Arena), &most)
	if err != nil || most != lazeprogram.Chunk {
		t.Errorf("%v, a write of %d bytes", err, most)
	}
}

// A call passes lists, maps and boxes by handle, whether they are in memory or built, and a list of u8
// inside a built value.
func TestArgumentsByHandle(t *testing.T) {
	decls := `"point":{"$type":"record","x":"u8"},"points":{"$type":"list","of":"point"},
		"ages":{"$type":"map","key":"string","value":"u32"},"next":{"$type":"box","of":"point"},
		"blobs":{"$type":"list","of":{"$type":"list","of":"u8"}},
		"h":{"$type":"interface","points":"points","ages":"ages","next":"next","blob":{"$type":"list","of":"u8"},
			"f":{"$type":"func","params":{"p":"points","a":"ages","n":"next","b":"blobs"},"result":"string"}}`
	json := map[string]string{"points": `[{"x":1},{"x":2}]`, "ages": `{"ada":36}`, "next": `{"x":7}`, "blob": `[3,4]`}
	var iface laze.Interface
	answer := func(member uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
		name := iface.MemberName(member)
		if v, ok := json[name]; ok {
			ty, _ := iface.MemberType(member)
			_, err := new(lazejson.Codec).Unmarshal(ty, []byte(v), call.Out)
			return 0, err
		}
		if err := iface.CheckArgs(member, args, new(laze.Arena)); err != nil {
			return 0, err
		}
		p, a, n, b := args[0].List, args[1].List, args[2].Value, args[3].List
		s := fmt.Sprint(p.Len(), p.Index(p.Len()-1, 1).U8(0), a.Index(0, 12).Str(0), a.Index(0, 12).U32(8), n.U8(0), b.Index(0, 8).List(0).Bytes())
		h, err := call.Out.New(8, 4)
		if err != nil {
			return 0, err
		}
		r, err := call.Out.NewString(s)
		h.PutStr(0, r)
		return 0, err
	}
	doc := `{"$schema":"laze:schema","$package":"example:set",` + decls + `,"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	for _, c := range []struct{ call, want string }{
		{"h.f(h.points, h.ages, h.next, [h.blob])", "2 2 ada 36 7 [3 4]"},
		{"h.f([h.points[0]], {'bob': 5u}, h.points[1], [h.blob, h.blob])", "1 1 bob 5 2 [3 4]"},
	} {
		pkg, set := loadSet(t, nil, doc, "{% define main %}{{ "+c.call+" }}{% end %}")
		iface, _ = pkg.Interface("h")
		in, err := lazeprogram.Instantiate(context.Background(), set, &fn{iface, answer})
		if err != nil {
			t.Fatal(err)
		}
		e, _ := in.Export("page")
		var out strings.Builder
		if err := e.Render(context.Background(), new(laze.Arena), 0, []laze.Arg{{Kind: laze.ArgSink, Sink: &out}}); err != nil || out.String() != c.want {
			t.Errorf("%s: %q, %v, want %q", c.call, &out, err, c.want)
		}
	}
}

// An object passes in an option of its type and in a list of its type, which here has no name.
func TestObjectArguments(t *testing.T) {
	decls := `"point":{"$type":"record","x":"u8"},"points":{"$type":"list","of":{"$type":"record","x":"u8"}},
		"h":{"$type":"interface","at":"point","list":"points",
			"some":{"$type":"func","params":{"p":{"$type":"option","of":"point"}},"result":"u32"},
			"count":{"$type":"func","params":{"ps":"points"},"result":"u32"}}`
	var out strings.Builder
	err := renderMain(t, decls, "{{ h.some(optional.of(h.at)) }} {{ h.count([h.list[0]]) }}", func(member uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
		switch member {
		case 0:
			lazetest.Must(call.Out.New(1, 1)).PutU8(0, 7)
			return 0, nil
		case 1:
			v := lazetest.Must(call.Out.New(8, 4))
			l := lazetest.Must(call.Out.NewList(1, 1, 1))
			l.Index(0, 1).PutU8(0, 8)
			v.PutList(0, l)
			return 0, nil
		case 2:
			return uint64(args[0].Value.U8(0))*10 + uint64(args[0].Value.U8(1)), nil
		}
		return uint64(args[0].List.Len())*10 + uint64(args[0].List.Index(0, 1).U8(0)), nil
	}, new(laze.Arena), &out)
	if err != nil || out.String() != "17 18" {
		t.Errorf("%q, %v", &out, err)
	}
}

// A list of u8 given to an export has no arena. As a fixed list of a host func it is copied to one, and an
// empty string in an argument has the pointer 1 (laze spec/layout.md).
func TestWrittenArguments(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","rgb":{"$type":"list","of":"u8","len":3},"names":{"$type":"list","of":"string"},
		"h":{"$type":"interface","f":{"$type":"func","params":{"c":"rgb","n":"names"},"result":"bool"}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"b":{"$type":"list","of":"u8"},"out":{"$type":"sink","of":"u8"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}{{ h.f(b, ['']) ? 1 : 0 }}{% end %}")
	iface, _ := pkg.Interface("h")
	answer := func(member uint32, args []laze.Arg, _ *laze.Call) (uint64, error) {
		if err := iface.CheckArgs(member, args, new(laze.Arena)); err != nil {
			return 0, err
		}
		c, n := args[0].Value, args[1].List.Index(0, 8)
		if got := []uint8{c.U8(0), c.U8(1), c.U8(2)}; !bytes.Equal(got, []byte{7, 8, 9}) || n.U32(0) != 1 || n.U32(4) != 0 {
			t.Errorf("%v and a string at (%d, %d), want [7 8 9] and (1, 0)", got, n.U32(0), n.U32(4))
		}
		return 1, nil
	}
	in, err := lazeprogram.Instantiate(context.Background(), set, &fn{iface, answer})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	args := []laze.Arg{{Kind: laze.ArgBytes, Bytes: []byte{7, 8, 9}}, {Kind: laze.ArgSink, Sink: io.Discard}}
	if err := e.Render(context.Background(), new(laze.Arena), 0, args); err != nil {
		t.Fatal(err)
	}
}
