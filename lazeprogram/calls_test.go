package lazeprogram_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// nested loads a chain of sets and returns the export of the first. Set k has one func, f, whose define is
// bodies[k], and imports the func of the next set as n.i.f. params are the JSON of the params of each f that
// come before its sink of u8.
func nested(t *testing.T, params string, bodies ...string) *lazeprogram.Export {
	t.Helper()
	docs := map[string][]byte{}
	var next *lazeprogram.Export
	for i := len(bodies) - 1; i >= 0; i-- {
		uses, imports := "", ""
		var impls []laze.Implementation
		if next != nil {
			uses, imports = fmt.Sprintf(`"$use":{"n":"example:p%d"},`, i+1), `"imports":["n.i"],`
			impls = append(impls, next)
		}
		doc := fmt.Sprintf(`{"$schema":"laze:schema","$package":"example:p%d",%s"i":{"$type":"interface","f":{"$type":"func","params":{%s"out":{"$type":"sink","of":"u8"}}}},"w":{"$type":"world",%s"exports":["i"]}}`, i, uses, params, imports)
		docs[fmt.Sprintf("example:p%d", i)] = []byte(doc)
		_, set := loadSet(t, docs, doc, "{% define f %}"+bodies[i]+"{% end %}")
		in, err := lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, impls...)
		if err != nil {
			t.Fatal(err)
		}
		next, _ = in.Export("i")
	}
	return next
}

// The renders of a chain of sets, each calling the next, run in one arena. Each takes what it needs of it, so
// the memory of a chain grows with its length, and not with a power of it.
func TestNestedSetsShareOneArena(t *testing.T) {
	const sets = 16
	bodies := slices.Repeat([]string{"{{ n.i.f([x[0] + 'y']) }}"}, sets)
	bodies[sets-1] = "{{ size(x[0]) }}"
	next := nested(t, `"x":{"$type":"list","of":"string"},`, bodies...)
	list := next.Interface().ParamType(0, 0)
	fits := func(a *laze.Arena, n int) bool {
		v := decode(t, list, `["`+strings.Repeat("x", n)+`"]`)
		a.Reset()
		var out bytes.Buffer
		switch err := render(next, a, v.Arg, laze.Arg{Stream: &out}); {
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
	// Each set but the last holds the text twice: as it built it and in the argument it wrote.
	a := lazetest.Arena()
	const share = 1 << 20 / (2 * (sets - 1))
	for n, want := range map[int]bool{100: true, share - 1000: true, share: false, 2 * share: false} {
		// Also in an arena that another render ran out of memory in.
		for range 2 {
			if got := fits(a, n); got != want {
				t.Errorf("%d bytes fit: %v, want %v", n, got, want)
			}
		}
	}
}

// loadSet compiles the text source src as a set of the package of doc, which uses the documents docs,
// and loads it.
func loadSet(t testing.TB, docs map[string][]byte, doc, src string) (*laze.Linked, *lazeprogram.Set) {
	t.Helper()
	return loadSetIn(t, lazeschema.Text, docs, doc, src)
}

// loadSetIn is loadSet of a source in mode.
func loadSetIn(t testing.TB, mode lazeschema.Mode, docs map[string][]byte, doc, src string) (*laze.Linked, *lazeprogram.Set) {
	t.Helper()
	l, err := lazetest.Build(doc, func(name string) ([]byte, error) { return docs[name], nil })
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := lazeschema.CompileSet(mode, l, []lazeschema.Source{{Label: "s.tmpl", Text: src}})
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
type answer func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error)

// fn is an implementation whose calls answer gives.
type fn struct {
	iface laze.Interface
	answer
}

func (f *fn) Interface() laze.Interface { return f.iface }

func (f *fn) Run(_ context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	return f.answer(a, member, args)
}

// text adds s to a's values as the result of a call.
func text(a *laze.Arena, s string) (uint64, error) {
	x, err := a.NewString(s)
	return x.Arg().Bits, err
}

// point adds a record of a u32 and a string to a's values as the result of a call.
func point(a *laze.Arena, name string) (uint64, error) {
	v, err := a.New(12, 4)
	if err != nil {
		return 0, err
	}
	s, err := a.NewString(name)
	if err != nil {
		return 0, err
	}
	v.PutStr(4, s)
	return v.Arg().Bits, nil
}

// exportMain compiles a set of the package example:set, which declares decls beside an interface page
// with a func main, and a world that imports the interface h and exports page. Its one source defines
// main as body. It returns page, with h implemented by answer.
func exportMain(t testing.TB, decls, body string, answer answer) (*lazeprogram.Export, error) {
	t.Helper()
	doc := `{"$schema":"laze:schema","$package":"example:set",` + decls + `,"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}\n"+body+"{% end %}")
	h, _ := pkg.Interface("h")
	in, err := lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, &fn{h, answer})
	if err != nil {
		return nil, err
	}
	e, _ := in.Export("page")
	return e, nil
}

// renderMain renders the func main of exportMain to out in a.
func renderMain(t *testing.T, decls, body string, answer answer, a *laze.Arena, out io.Writer) error {
	t.Helper()
	e, err := exportMain(t, decls, body, answer)
	if err != nil {
		return err
	}
	return render(e, a, laze.Arg{Stream: out})
}

// render calls the first func of e with args in a.
func render(e *lazeprogram.Export, a *laze.Arena, args ...laze.Arg) error {
	var all [laze.MaxParams]laze.Arg
	copy(all[:], args)
	_, err := laze.Call(context.Background(), a, e, 0, all[:e.Interface().Params(0)])
	return err
}

// An argument with no room in the arena stops the render too_large before host code runs.
func TestArgumentWithoutRoomStops(t *testing.T) {
	decls := `"strs":{"$type":"list","of":"string"},"h":{"$type":"interface","f":{"$type":"func","params":{"x":"strs"},"result":"u32"}}`
	called := false
	answer := func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
		called = true
		return 0, nil
	}
	long := `"` + strings.Repeat("b", 20_000) + `"`
	body := "{{ h.f([" + strings.Repeat(long+",", 3) + long + "]) }}"
	var got strings.Builder
	if err := renderMain(t, decls, body, answer, lazetest.Arena(), &got); got.String() != "0" || err != nil || !called {
		t.Fatalf("%q, %v, called %v", &got, err, called)
	}
	called = false
	if err := renderMain(t, decls, body, answer, laze.NewArena(make([]byte, 60_000), 1<<24), io.Discard); !errors.Is(err, laze.ErrTooLarge) || called {
		t.Errorf("%v, called %v", err, called)
	}
}

// An operation takes all of its memory from its arena, from its first run on.
func TestArenaIsAllTheMemory(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"x":"string","out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`
	_, set := loadSet(t, nil, doc, "{% define main %}{{ strings.quote(x.upperAscii().replace('A', 'bé')).trim().split('b').join('c').substring(9) }}{% end %}")
	in := lazetest.Must(lazeprogram.Instantiate(context.Background(), new(laze.Arena), set))
	builtins, _ := in.Export("page")
	long := lazetest.Must(lazetest.Arena().NewString(strings.Repeat("a", 1000))).Arg()
	sink := laze.Arg{Stream: io.Discard}

	// A result in memory, and an object copied into an argument.
	decls := `"point":{"$type":"record","x":"u32","name":"string"},"points":{"$type":"list","of":"point"},
		"h":{"$type":"interface","at":{"$type":"func","result":"point"},"count":{"$type":"func","params":{"ps":"points"},"result":"u32"}}`
	calls := lazetest.Must(exportMain(t, decls, "{{ h.at().name }}{{ h.count([h.at(), h.at()]) }}", func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		if member == 1 {
			return uint64(args[0].List().Len()), nil
		}
		return point(a, "a name of more than a few bytes")
	}))
	sets := chain(t, "xxxx", "a{{ ui.ui.pad() }}{{ size(ui.ui.pad()) }}")

	rules := lazetest.Must(lazeprogram.NewRules(hello.TypeUser))
	user := lazetest.Must(hello.NewUser(lazetest.Arena()))
	const json = `{"name":"Ada Lovelace"}`
	reader := strings.NewReader("")
	for _, c := range []struct {
		name string
		run  func(a *laze.Arena) error
	}{
		{"validate", func(a *laze.Arena) error { return laze.Validate(a, user) }},
		{"check", func(a *laze.Arena) error {
			for _, err := range rules.Check(a, user) {
				if err != nil {
					return err
				}
			}
			return nil
		}},
		{"builtins", func(a *laze.Arena) error { return render(builtins, a, long, sink) }},
		{"host calls", func(a *laze.Arena) error { return render(calls, a, sink) }},
		{"calls between sets", func(a *laze.Arena) error { return render(sets, a, sink) }},
		{"write JSON", func(a *laze.Arena) error {
			return lazejson.Marshal(io.Discard, a, user)
		}},
		{"read JSON", func(a *laze.Arena) error {
			reader.Reset(json)
			_, err := lazejson.Unmarshal[hello.User](a, reader)
			return err
		}},
	} {
		a := laze.NewArena(make([]byte, 64<<10), 1<<24)
		if n := testing.AllocsPerRun(10, func() {
			a.Reset()
			if err := c.run(a); err != nil {
				t.Fatal(err)
			}
		}); n != 0 {
			t.Errorf("%s: %v allocations", c.name, n)
		}
		if err := c.run(laze.NewArena(make([]byte, 8), 1<<24)); !errors.Is(err, laze.ErrTooLarge) {
			t.Errorf("%s in 8 bytes: %v, want too large", c.name, err)
		}
	}
}

// A page of text renders in a small arena wherever its values end, or fails with ErrTooLarge.
func TestTextInSmallArena(t *testing.T) {
	e := nested(t, "", "hello")
	for size := 64; size < 4<<10; size += 8 {
		for _, values := range []int{0, 1, size - 40} {
			a := laze.NewArena(make([]byte, size), 1<<20)
			lazetest.Must(a.New(uint32(values), 1))
			var out strings.Builder
			err := render(e, a, laze.Arg{Stream: &out})
			if err == nil && out.String() != "hello" || err != nil && (!errors.Is(err, laze.ErrTooLarge) || size-values > 1<<10) {
				t.Fatalf("%d bytes with %d of values: %q, %v", size, values, &out, err)
			}
		}
	}
}

// Text that is not UTF-8 is not a string argument, also where the arena has no room for the render. One that took it
// would write bytes that an earlier render left in the arena.
func TestTextArgumentNotUTF8(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"x":"string","out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`
	_, set := loadSet(t, nil, doc, "{% define main %}{{ strings.quote(x) }}{% end %}")
	in, err := lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	var out strings.Builder
	args := []laze.Arg{laze.String(lazetest.Must(lazetest.Arena().NewBytes([]byte("\xff\xff")))).Arg(), {Stream: &out}}
	want := "call_failed: page.main's argument x: bad_utf8 at offset 8"
	for _, a := range []*laze.Arena{lazetest.Arena(), laze.NewArena(make([]byte, laze.Reserved), 0)} {
		if err := render(e, a, args...); err == nil || !strings.HasSuffix(err.Error(), want) || out.Len() != 0 {
			t.Errorf("render: %v after %q, want %s", err, &out, want)
		}
	}
}

// A result that is not a value of its type fails its call, as does text that is not UTF-8 in a call that is a value.
func TestInvalidResults(t *testing.T) {
	decls := `"h":{"$type":"interface","b":{"$type":"func","result":"bool"},"s":{"$type":"func","result":"string"},"l":{"$type":"func","result":{"$type":"list","of":"s64"}},"f":{"$type":"func","result":"rights"},"w":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"rights":{"$type":"flags","flags":["on"]}`
	// A bool of 2, flags with a bit past the last, and a string and a list of 5 where the arena holds
	// nothing.
	answer := func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		switch member {
		case 0, 3:
			return 2, nil
		case 4:
			_, err := io.WriteString(args[0].Stream.(io.Writer), "a\xc3")
			return 0, err
		}
		return 1<<20 | 5<<32, nil
	}
	for _, c := range []struct{ call, want string }{
		{"h.b() ? 1 : 2", "2:4: call_failed: h.b: the result is not a value of its type"},
		{"h.s()", "2:4: call_failed: h.s: the result is not valid: out_of_bounds at offset 1048576"},
		{"size(h.l())", "2:9: call_failed: h.l: the result is not valid: out_of_bounds at offset 1048576"},
		{"h.f().on ? 1 : 2", "2:4: call_failed: h.f: the result is not a value of its type"},
		{"size(h.w())", "2:9: call_failed: h.w: it wrote text that is not UTF-8"},
	} {
		err := renderMain(t, decls, "{{ "+c.call+" }}", answer, lazetest.Arena(), io.Discard)
		if err == nil || err.Error() != "s.tmpl:"+c.want {
			t.Errorf("%s: %v, want %s", c.call, err, c.want)
		}
	}
	// A value whose bits are no value of its type fails the instance.
	err := renderMain(t, `"h":{"$type":"interface","v":"bool"}`, "{{ h.v ? 1 : 2 }}", answer, lazetest.Arena(), io.Discard)
	if want := "the value h.v: call_failed: the result is not a value of its type"; err == nil || err.Error() != want {
		t.Errorf("%v, want %s", err, want)
	}
}

// A host whose result does not fit the arena it writes in fails with ErrTooLarge, which stops the
// render too_large.
func TestResultWithoutRoomStops(t *testing.T) {
	decls := `"strs":{"$type":"list","of":"string"},"h":{"$type":"interface","f":{"$type":"func","result":"strs"}}`
	answer := func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
		l, err := a.NewList(2, 8, 4)
		if err != nil {
			return 0, err
		}
		for i, x := range []string{"a", strings.Repeat("b", 100_000)} {
			s, err := a.NewString(x)
			if err != nil {
				return 0, err
			}
			l.Index(uint32(i), 8).PutStr(0, s)
		}
		return l.Arg().Bits, nil
	}
	var got strings.Builder
	if err := renderMain(t, decls, "{{ size(h.f()[1]) }}", answer, lazetest.Arena(), &got); got.String() != "100000" || err != nil {
		t.Fatalf("%q, %v", &got, err)
	}
	if err := renderMain(t, decls, "{{ size(h.f()[1]) }}", answer, laze.NewArena(make([]byte, 60_000), 1<<24), io.Discard); !errors.Is(err, laze.ErrTooLarge) {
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
		in, err := lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, impls...)
		if err != nil {
			t.Fatal(err)
		}
		e, _ := in.Export(name)
		return e
	}
	ui := load(string(docs["example:ui"]), "{% define pad %}"+pad+"{% end %}", "ui")
	return load(top, "{% define main %}"+body+"{% end %}", "top", ui)
}

// A render takes its steps from its arena. One step less than it takes stops it, with its place.
func TestSteps(t *testing.T) {
	e := chain(t, "xxxx", "{{ size(ui.ui.pad()) }}")
	run := func(a *laze.Arena) error { return render(e, a, laze.Arg{Stream: io.Discard}) }
	a := lazetest.Arena()
	steps := a.Steps()
	if err := run(a); err != nil {
		t.Fatal(err)
	}
	took := steps - a.Steps()
	if err := run(a); err != nil || took == 0 || a.Steps() != steps-2*took {
		t.Fatalf("%v, %d steps left of %d, and a render takes %d", err, a.Steps(), steps, took)
	}
	a = laze.NewArena(make([]byte, 1<<10), took)
	if err := run(a); err != nil || a.Steps() != 0 {
		t.Errorf("%v, with %d steps left", err, a.Steps())
	}
	var re *lazeprogram.RenderError
	if err := run(laze.NewArena(make([]byte, 1<<10), took-1)); !errors.Is(err, laze.ErrCostLimit) || !errors.As(err, &re) || re.Line != 1 {
		t.Errorf("one step less: %v", err)
	}
}

// What a call holds is within the arena of the render: its result, or what it writes when its call is a value,
// also where the call hides the error of its sink.
func TestCallsHoldWhatTheArenaAllows(t *testing.T) {
	written := 0
	answer := func(_ *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
		for {
			if _, err := args[0].Stream.(io.Writer).Write(make([]byte, 1<<10)); err != nil {
				return 0, nil
			}
			written += 1 << 10
		}
	}
	decls := `"h":{"$type":"interface","f":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}}`
	if err := renderMain(t, decls, "{{ size(h.f()) }}", answer, lazetest.Arena(), io.Discard); !errors.Is(err, laze.ErrTooLarge) || written < 1<<19 || written > 1<<20 {
		t.Errorf("%v after %d bytes", err, written)
	}
}

// A render of HTML without a sink of reports drops them, also those of a set it calls.
func TestNoReports(t *testing.T) {
	docs := map[string][]byte{"example:ui": []byte(`{"$schema":"laze:schema","$package":"example:ui","$use":{"html":"laze:html"},
		"ui":{"$type":"interface","link":{"$type":"func","params":{"to":"string","out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"w":{"$type":"world","exports":["ui"]}}`)}
	top := `{"$schema":"laze:schema","$package":"example:top","$use":{"ui":"example:ui","html":"laze:html"},
		"top":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"w":{"$type":"world","imports":["ui.ui"],"exports":["top"]}}`
	_, set := loadSetIn(t, lazeschema.HTML, docs, string(docs["example:ui"]), `{% define link %}<a href="{{ to }}"></a>{% end %}`)
	link, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set)).Export("ui")
	_, set = loadSetIn(t, lazeschema.HTML, docs, top, `{% define main %}<p>{{ ui.ui.link('javascript:x') }}</p>{% end %}`)
	e, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, link)).Export("top")
	var out strings.Builder
	if err := render(e, lazetest.Arena(), laze.Arg{Stream: &out}); err != nil || out.String() != `<p><a href="about:invalid#laze"></a></p>` {
		t.Errorf("%q, %v", &out, err)
	}
}

// The error of host code is found in that of the render, with its text, also that of a sink of its own.
func TestCallCause(t *testing.T) {
	busy := &laze.CallError{Code: "busy"}
	for _, c := range []struct {
		err, cause error
		text       string
	}{
		{context.Canceled, context.Canceled, "call_failed: h.f: context canceled"},
		{&laze.CallError{Code: "refused", Err: context.Canceled}, context.Canceled, "call_failed: h.f: refused: context canceled"},
		{busy, busy, "busy: h.f: the implementation is in another call"},
	} {
		err := renderMain(t, `"h":{"$type":"interface","f":{"$type":"func","result":"bool"}}`, "{{ h.f() ? 1 : 0 }}",
			func(*laze.Arena, uint32, []laze.Arg) (uint64, error) { return 0, c.err }, lazetest.Arena(), io.Discard)
		if !errors.Is(err, c.cause) || !strings.HasSuffix(err.Error(), c.text) {
			t.Error(err)
		}
	}
}

// An object is an argument of a type without a name: the option of its type, and a list of the same
// anonymous record.
func TestObjectArguments(t *testing.T) {
	decls := `"point":{"$type":"record","x":"u8"},"points":{"$type":"list","of":{"$type":"record","x":"u8"}},
		"h":{"$type":"interface","at":{"$type":"func","result":"point"},"list":{"$type":"func","result":"points"},
		"some":{"$type":"func","params":{"p":{"$type":"option","of":"point"}},"result":"u32"},"count":{"$type":"func","params":{"ps":"points"},"result":"u32"}}`
	var out strings.Builder
	err := renderMain(t, decls, "{{ h.some(optional.of(h.at())) }} {{ h.count([h.list()[0]]) }}", func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		switch member {
		case 0:
			v, err := a.New(1, 1)
			if err != nil {
				return 0, err
			}
			v.PutU8(0, 7)
			return v.Arg().Bits, nil
		case 1:
			l, err := a.NewBytes([]byte{8})
			return l.Arg().Bits, err
		case 2:
			return uint64(args[0].View().U8(0))*10 + uint64(args[0].View().U8(1)), nil
		}
		return uint64(args[0].List().Len()*10 + uint32(args[0].List().Index(0, 1).U8(0))), nil
	}, lazetest.Arena(), &out)
	if err != nil || out.String() != "17 18" {
		t.Errorf("%q, %v", &out, err)
	}
}

// The error of a value that fails is found in that of Instantiate.
func TestValueErrors(t *testing.T) {
	for _, want := range []error{laze.ErrCostLimit, laze.ErrTooLarge, errors.New("gone")} {
		_, err := exportMain(t, `"h":{"$type":"interface","v":"bool"}`, "{{ h.v ? 1 : 2 }}", func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) { return 0, want })
		if !errors.Is(err, want) || err.Error() != "the value h.v: "+want.Error() {
			t.Errorf("%v, want %v", err, want)
		}
	}
}

// A value that a set imports fits in the arena that Instantiate reads it in.
func TestLargeValue(t *testing.T) {
	size := 0
	value := func() error {
		_, err := exportMain(t, `"h":{"$type":"interface","v":"string"}`, "{{ h.v }}", func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
			return text(a, strings.Repeat("a", size))
		})
		return err
	}
	for _, c := range []struct {
		size int
		want error
	}{{1_000_000, nil}, {1 << 20, laze.ErrTooLarge}} {
		if size = c.size; !errors.Is(value(), c.want) {
			t.Errorf("a value of %d bytes: %v, want %v", size, value(), c.want)
		}
	}
}

// Host code that appends to its arguments changes nothing but its own.
func TestHostCodeAppends(t *testing.T) {
	decls := `"bytes":{"$type":"list","of":"u8"},"h":{"$type":"interface","s":{"$type":"func","params":{"s":"string"},"result":"string"},"b":{"$type":"func","params":{"b":"bytes"},"result":"u32"}}`
	body := "{% let a = h.s('a constant') %}{% let b = h.s('another') %}{{ h.s(a) }}{{ h.s(b) }}{{ a }}{{ b }}{{ h.b([1u, 2u]) }} and text"
	want := ""
	for _, appends := range []bool{false, true} {
		e := lazetest.Must(exportMain(t, decls, body, func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
			b := args[0].List().Bytes()
			if appends {
				_ = append(b, "XXXXXXXXXXXXXXXXXXXXXXXX"...)
			}
			if member == 0 {
				return text(a, string(b))
			}
			return uint64(len(b)), nil
		}))
		var out strings.Builder
		if err := render(e, lazetest.Arena(), laze.Arg{Stream: &out}); err != nil {
			t.Fatal(err)
		}
		if want == "" {
			want = out.String()
		}
		if out.String() != want {
			t.Errorf("appends %v: %q, want %q", appends, &out, want)
		}
	}
}

// An error shows only the start of a long argument or key.
func TestLongTextInErrors(t *testing.T) {
	decls := `"h":{"$type":"interface","s":{"$type":"func","result":"string"},"c":{"$type":"func","params":{"c":"char"},"result":"u32"}}`
	start := "a" + strings.Repeat("é", 31) + "..."
	for body, want := range map[string]string{
		"{{ h.c(h.s()) }}":      `"` + start + `" is not a char`,
		"{{ {'a': 1}[h.s()] }}": "no such key: " + start,
	} {
		err := renderMain(t, decls, body, func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
			return text(a, "a"+strings.Repeat("é", 10_000))
		}, lazetest.Arena(), io.Discard)
		if err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("%s: %v, want %s", body, err, want)
		}
	}
}

// A render reads its arguments in place, also after it wrote those of a call.
func TestArgumentAfterACall(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","strs":{"$type":"list","of":"string"},"h":{"$type":"interface","f":{"$type":"func","params":{"x":"strs"},"result":"string"}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"x":"strs","out":{"$type":"sink","of":"u8"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}{{ h.f(x.map(y, y + y)) }};{{ x[0] }}{% end %}")
	h, _ := pkg.Interface("h")
	strs, _ := pkg.Lookup("strs")
	// f returns the first string of its argument.
	in, err := lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, &fn{h, func(a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
		return text(a, args[0].List().Index(0, 8).Str(0).String())
	}})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	a := lazetest.Arena()
	v, err := lazejson.Decode(a, strs, strings.NewReader(`["`+strings.Repeat("x", 1000)+`"]`))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("x", 2000) + ";" + strings.Repeat("x", 1000)
	work := lazetest.Arena()
	for range 2 {
		var out strings.Builder
		err := render(e, work, v.Arg, laze.Arg{Stream: &out})
		if err != nil || out.String() != want {
			t.Errorf("%d bytes, want %d, %v", out.Len(), len(want), err)
		}
	}
}

// The code that an operation runs may use its arena: a sink, and the body of a loop over violations, whose values
// stay.
func TestArenaInUse(t *testing.T) {
	a := lazetest.Arena()
	page := chain(t, "xxxx", "a{{ ui.ui.pad() }}{{ size(ui.ui.pad()) }}")
	rules := lazetest.Must(lazeprogram.NewRules(hello.TypeUser))
	user := lazetest.Must(hello.NewUser(lazetest.Arena())).VALUE()
	violations := func(body func()) (got []string) {
		for v, err := range rules.Check(a, user) {
			if body(); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprint(v.Path(), ": ", v.Message))
		}
		return got
	}
	render := func(sink io.Writer) {
		if err := render(page, a, laze.Arg{Stream: sink}); err != nil {
			t.Fatal(err)
		}
	}
	want := violations(func() {})
	var kept []laze.String
	use := func() {
		clear((*arena.Arena)(a).Free())
		if got := violations(func() {}); len(got) == 0 || !slices.Equal(got, want) {
			t.Errorf("a check in use of its arena: %q, want %q", got, want)
		}
		kept = append(kept, lazetest.Must(a.NewString("kept")))
		var out strings.Builder
		render(&out)
		if out.String() != "axxxx4" {
			t.Errorf("a render in use of its arena: %q", &out)
		}
	}
	var out strings.Builder
	render(writerFunc(func(b []byte) (int, error) { use(); return out.Write(b) }))
	if out.String() != "axxxx4" {
		t.Errorf("a render whose sink uses its arena: %q", &out)
	}
	if got := violations(use); !slices.Equal(got, want) {
		t.Errorf("a check whose loop uses its arena: %q, want %q", got, want)
	}
	for _, s := range kept {
		if s.String() != "kept" {
			t.Errorf("a value that the code added is then %q", s)
		}
	}
	if n := uint32(4 * len(kept)); a.Len() != laze.Reserved+n || len(kept) < 4 {
		t.Errorf("the arena holds %d bytes, and the code added %d", a.Len()-laze.Reserved, n)
	}
}

// Code behind a value that an instance imports can't reach what the arena holds, during Instantiate or after.
func TestInstantiateGuardsTheArena(t *testing.T) {
	pkg, set := loadSet(t, nil, `{"$schema":"laze:schema","$package":"example:set",
		"h":{"$type":"interface","name":"string"},
		"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`, "{% define main %}{{ h.name }}{% end %}")
	h, _ := pkg.Interface("h")
	a := laze.NewArena(make([]byte, 1<<10), 1<<10)
	mine, end := lazetest.Must(a.NewString("mine")), a.Len()
	var kept *laze.Arena
	in, err := lazeprogram.Instantiate(context.Background(), a, set, &fn{h, func(own *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
		kept = own
		if a.Reset(); a.Len() != end {
			t.Error("a reset of the given arena dropped its values")
		}
		if _, err := a.NewString("x"); !errors.Is(err, laze.ErrTooLarge) {
			t.Errorf("the given arena had room: %v", err)
		}
		return text(own, mine.String()+" too")
	}})
	if err != nil {
		t.Fatal(err)
	}
	next := lazetest.Must(a.NewString("next"))
	kept.Reset()
	if _, err := kept.NewString("late"); !errors.Is(err, laze.ErrTooLarge) {
		t.Errorf("the arena of the import had room after Instantiate: %v", err)
	}
	e, _ := in.Export("page")
	var out strings.Builder
	if err := render(e, a, laze.Arg{Stream: &out}); err != nil || out.String() != "mine too" || mine.String()+next.String() != "minenext" {
		t.Errorf("%q, %q and %q, %v", &out, mine, next, err)
	}
}

// Flags that a set imports are read in the arena of the instance, while a render works in another.
func TestImportedFlags(t *testing.T) {
	answer := func(*laze.Arena, uint32, []laze.Arg) (uint64, error) { return 2, nil }
	var out strings.Builder
	err := renderMain(t, `"h":{"$type":"interface","v":"rights"},"rights":{"$type":"flags","flags":["r","w"]}`,
		"{{ h.v.r ? 1 : 0 }}{{ h.v.w ? 1 : 0 }}", answer, lazetest.Arena(), &out)
	if err != nil || out.String() != "01" {
		t.Errorf("%q, %v", &out, err)
	}
}

// A set that imports no values runs no code, so it needs no room and no call.
func TestInstantiateWithoutValues(t *testing.T) {
	_, set := loadSet(t, nil, `{"$schema":"laze:schema","$package":"example:set",
		"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},
		"web":{"$type":"world","exports":["page"]}}`, "{% define main %}{{ [1, 2].size() }}{% end %}")
	a := new(laze.Arena)
	for range arena.MaxDepth {
		(*arena.Arena)(a).Enter()
	}
	in, err := lazeprogram.Instantiate(context.Background(), a, set)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	var out strings.Builder
	if err := render(e, lazetest.Arena(), laze.Arg{Stream: &out}); err != nil || out.String() != "2" {
		t.Errorf("%q, %v", &out, err)
	}
}

// One arena makes an instance, and serves request after request, while other arenas render it.
func TestInstanceAndRequestsShareAnArena(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","site":{"$type":"record","name":"string"},
		"h":{"$type":"interface","site":"site","shout":{"$type":"func","params":{"s":"site"},"result":"string"}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"who":"string","out":{"$type":"sink","of":"u8"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}{{ h.site.name }}: hello {{ who }}, {{ h.shout(h.site) }}{% end %}")
	h, _ := pkg.Interface("h")
	in := &fn{h, func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		if member == 1 {
			return text(a, strings.ToUpper(args[0].View().Str(0).String()))
		}
		name, err := a.NewString("Books")
		if err != nil {
			return 0, err
		}
		site, err := a.New(8, 4)
		if err == nil {
			site.PutStr(0, name)
		}
		return site.Arg().Bits, err
	}}
	a := laze.NewArena(make([]byte, 4<<10), 1<<20)
	e, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), a, set, in)).Export("page")
	end := a.Len()
	serve := func(a *laze.Arena, who string) {
		a.Reset()
		var out strings.Builder
		name, err := a.NewString(who)
		if err == nil {
			err = render(e, a, name.Arg(), laze.Arg{Stream: &out})
		}
		if want := "Books: hello " + who + ", BOOKS"; err != nil || out.String() != want {
			t.Errorf("%q, want %q, %v", &out, want, err)
		}
	}
	var others sync.WaitGroup
	for range 3 {
		others.Go(func() {
			a := laze.NewArena(make([]byte, 4<<10), 1<<24)
			for i := range 50 {
				serve(a, strconv.Itoa(i))
			}
		})
	}
	for i := range 50 {
		serve(a, strconv.Itoa(i))
	}
	others.Wait()
	if a.Reset(); a.Len() != end {
		t.Errorf("the arena ends at %d after Reset, and at %d after Instantiate", a.Len(), end)
	}
	// An instance that fails leaves the arena as it was.
	if _, err := lazeprogram.Instantiate(context.Background(), a, set, &fn{h, func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
		lazetest.Must(a.New(100, 1))
		return 0, nil
	}}); err == nil || a.Len() != end {
		t.Errorf("an instance of a value that is not valid: %v, and the arena ends at %d", err, a.Len())
	}
}

// Two checks in one arena whose loops take turns are out of order, which panics.
func TestInterleavedChecks(t *testing.T) {
	a := lazetest.Arena()
	rules := lazetest.Must(lazeprogram.NewRules(hello.TypeUser))
	user := lazetest.Must(hello.NewUser(lazetest.Arena())).VALUE()
	lazetest.MustPanic(t, "a check that ends inside a later one", func() {
		next, stop := iter.Pull2(rules.Check(a, user))
		defer stop()
		next()
		other, end := iter.Pull2(rules.Check(a, user))
		defer end()
		other()
		next()
	})
}

// writerFunc is a func as an io.Writer.
type writerFunc func(b []byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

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

// After a func that panics, Reset makes the arena whole again.
func TestResetAfterPanic(t *testing.T) {
	decls := `"h":{"$type":"interface","f":{"$type":"func","params":{"n":"u32"},"result":"u32"},"part":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}}`
	bug := func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		lazetest.Must(a.New(100, 1))
		if member == 1 {
			lazetest.Must(args[0].Stream.(io.Writer).Write([]byte("part")))
		}
		panic("a bug")
	}
	a := lazetest.Arena()
	for i := range 100 {
		e := lazetest.Must(exportMain(t, decls, []string{"{{ h.f(1u) }}", "{{ h.part() }}", "{{ size(h.part()) }}"}[i%3], bug))
		func() {
			defer func() {
				if r := recover(); r != "a bug" {
					t.Fatal(r)
				}
			}()
			render(e, a, laze.Arg{Stream: io.Discard})
		}()
		a.Reset()
	}
	if n := len((*arena.Arena)(a).Free()); n != 1<<20-laze.Reserved {
		t.Errorf("%d bytes free", n)
	}
}

// A func has at most 16 params, with its sink.
func TestMostParams(t *testing.T) {
	var params, args []string
	for i := range 15 {
		params, args = append(params, fmt.Sprintf(`"p%d":"u32",`, i)), append(args, fmt.Sprintf("%du", i))
	}
	decls := `"h":{"$type":"interface","f":{"$type":"func","params":{` + strings.Join(params, "") + `"out":{"$type":"sink","of":"u8"}}}}`
	e := lazetest.Must(exportMain(t, decls, "{{ h.f("+strings.Join(args, ", ")+") }}", func(a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
		_, err := fmt.Fprint(args[15].Stream.(io.Writer), args[14].Bits)
		return 0, err
	}))
	var out strings.Builder
	if err := render(e, lazetest.Arena(), laze.Arg{Stream: &out}); err != nil || out.String() != "14" {
		t.Errorf("%q, %v", &out, err)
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
	answer := func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		name := iface.MemberName(member)
		if v, ok := json[name]; ok {
			ty, _ := iface.MemberType(member)
			x, err := decodeArg(a, ty, []byte(v))
			return x.Bits, err
		}
		p, ages, n, b := args[0].List(), args[1].List(), args[2].View(), args[3].List()
		s := fmt.Sprint(p.Len(), p.Index(p.Len()-1, 1).U8(0), ages.Index(0, 12).Str(0), ages.Index(0, 12).U32(8), n.U8(0), b.Index(0, 8).List(0).Bytes())
		return text(a, s)
	}
	doc := `{"$schema":"laze:schema","$package":"example:set",` + decls + `,"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	for _, c := range []struct{ call, want string }{
		{"h.f(h.points, h.ages, h.next, [h.blob])", "2 2 ada 36 7 [3 4]"},
		{"h.f([h.points[0]], {'bob': 5u}, h.points[1], [h.blob, h.blob])", "1 1 bob 5 2 [3 4]"},
	} {
		pkg, set := loadSet(t, nil, doc, "{% define main %}{{ "+c.call+" }}{% end %}")
		iface, _ = pkg.Interface("h")
		in, err := lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, &fn{iface, answer})
		if err != nil {
			t.Fatal(err)
		}
		e, _ := in.Export("page")
		var out strings.Builder
		if err := render(e, lazetest.Arena(), laze.Arg{Stream: &out}); err != nil || out.String() != c.want {
			t.Errorf("%s: %q, %v, want %q", c.call, &out, err, c.want)
		}
	}
}

// A list of u8 given to an export is copied where a fixed list is the param of a host func, and an
// empty string in an argument has the pointer 1 (laze spec/layout.md).
func TestWrittenArguments(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","rgb":{"$type":"list","of":"u8","len":3},"names":{"$type":"list","of":"string"},
		"h":{"$type":"interface","f":{"$type":"func","params":{"c":"rgb","n":"names"},"result":"bool"}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"b":{"$type":"list","of":"u8"},"out":{"$type":"sink","of":"u8"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}{{ h.f(b, ['']) ? 1 : 0 }}{% end %}")
	iface, _ := pkg.Interface("h")
	answer := func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		c, n := args[0].View(), args[1].List().Index(0, 8)
		if got := []uint8{c.U8(0), c.U8(1), c.U8(2)}; !bytes.Equal(got, []byte{7, 8, 9}) || n.U32(0) != 1 || n.U32(4) != 0 {
			t.Errorf("%v and a string at (%d, %d), want [7 8 9] and (1, 0)", got, n.U32(0), n.U32(4))
		}
		return 1, nil
	}
	in, err := lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, &fn{iface, answer})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	b := lazetest.Must(lazetest.Arena().NewBytes([]byte{7, 8, 9}))
	if err := render(e, lazetest.Arena(), b.Arg(), laze.Arg{Stream: io.Discard}); err != nil {
		t.Fatal(err)
	}
}

// A JSON hole of an object that is too long to hold writes it to the sink in pieces, after what comes before it,
// with the same bytes as one that is held. If the object has no JSON, none of it is written.
func TestLongObjects(t *testing.T) {
	const doc = `{"$schema":"laze:schema","$package":"example:set","$use":{"html":"laze:html"},
		"pair":{"$type":"record","k":"string","v":"string"},"pairs":{"$type":"list","of":"pair","$json":{"entries":true}},"data":{"$type":"record","pairs":"pairs"},
		"page":{"$type":"interface","main":{"$type":"func","params":{"x":"data","out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"web":{"$type":"world","exports":["page"]}}`
	const before, after = `<p>before</p><script type="application/json">`, `</script><p>after</p>`
	pkg, set := loadSetIn(t, lazeschema.HTML, nil, doc, "{% define main %}"+before+"{{ x }}"+after+"{% end %}")
	in := lazetest.Must(lazeprogram.Instantiate(context.Background(), new(laze.Arena), set))
	e, _ := in.Export("page")
	ty, _ := pkg.Lookup("data")
	for _, pairs := range []int{1, 300, 5000} {
		var in strings.Builder
		for i := range pairs {
			fmt.Fprintf(&in, `,"key %06d":"<b>é</b>"`, i)
		}
		v := lazetest.Must(lazejson.Decode(lazetest.Arena(), ty, strings.NewReader(`{"pairs":{`+in.String()[1:]+`}}`)))
		var want strings.Builder
		lazetest.Check(lazejson.MarshalHTML(&want, lazetest.Arena(), v))
		// The least one has room for the check of the argument, which takes 4 bytes for each pair.
		for _, size := range []int{24 << 10, 40 << 10, 1 << 20} {
			var out strings.Builder
			writes := 0
			sink := writerFunc(func(b []byte) (int, error) {
				if writes++; len(b) > lazeprogram.Chunk {
					t.Errorf("a piece of %d bytes", len(b))
				}
				return out.Write(b)
			})
			err := render(e, laze.NewArena(make([]byte, size), 1<<24), v.Arg, laze.Arg{Stream: sink})
			if err != nil || out.String() != before+want.String()+after {
				t.Errorf("%d pairs in %d bytes: %d bytes, want %d, %v", pairs, size, out.Len(), want.Len()+len(before)+len(after), err)
			}
			gone := errors.New("gone")
			for n := range writes {
				if err := render(e, laze.NewArena(make([]byte, size), 1<<24), v.Arg, laze.Arg{Stream: &failing{n, gone}}); !errors.Is(err, gone) {
					t.Errorf("%d pairs in %d bytes, a sink that is gone after %d writes: %v", pairs, size, n, err)
				}
			}
		}
		if pairs == 1 {
			continue
		}
		// The last key repeats the first one.
		list := v.Arg.View().List(0)
		list.Index(list.Len()-1, 16).PutStr(0, lazetest.Must(v.Arg.Arena.NewString("key 000000")))
		var out strings.Builder
		err := render(e, lazetest.Arena(), v.Arg, laze.Arg{Stream: &out})
		if err == nil || !strings.HasSuffix(err.Error(), "can't write JSON: duplicate_key") || out.Len() > 0 {
			t.Errorf("%d pairs with a repeated key: %v, and %d bytes are written", pairs, err, out.Len())
		}
	}
}

// No string that a render builds is of 2^28 bytes or more, also in an arena that has the room.
func TestLongestBuiltString(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"x":"string","out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`
	_, set := loadSet(t, nil, doc, "{% define main %}{{ size(x.replace('a', x)) }}{% end %}")
	e, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), new(laze.Arena), set)).Export("page")
	// The run touches none of the block if it stops before it writes the string.
	block := make([]byte, 1<<28+1<<20)
	for n, want := range map[int]error{1 << 10: nil, 1 << 14: laze.ErrTooLarge} {
		x := lazetest.Must(lazetest.Arena().NewString(strings.Repeat("a", n)))
		var out strings.Builder
		err := render(e, laze.NewArena(block, 1<<30), x.Arg(), laze.Arg{Stream: &out})
		if !errors.Is(err, want) || err == nil && out.String() != strconv.Itoa(n*n) {
			t.Errorf("a string of %d bytes: %q, %v, want %v", n*n, &out, err, want)
		}
	}
}

// A list that a render writes as an argument has less than 2^28 bytes, however many elements a sender gives it.
func TestLongestWrittenArgument(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set",
		"block":{"$type":"record","data":{"$type":"list","of":"u8","len":65536}},
		"h":{"$type":"interface","count":{"$type":"func","params":{"bs":{"$type":"list","of":"block"}},"result":"u32"}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"xs":{"$type":"list","of":"u8"},"b":"block","out":{"$type":"sink","of":"u8"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}{{ h.count(xs.map(x, b)) }}{% end %}")
	h, _ := pkg.Interface("h")
	e, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), new(laze.Arena), set, &fn{h, func(_ *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
		return uint64(args[0].List().Len()), nil
	}})).Export("page")
	values := lazetest.Arena()
	b := lazetest.Must(values.New(1<<16, 1))
	// Each number of elements times 2^16 bytes is 2^32 or just past it.
	for _, n := range []int{1 << 16, 1<<16 + 1} {
		xs := lazetest.Must(values.NewBytes(make([]byte, n)))
		a := laze.NewArena(make([]byte, 4<<20), 1<<40)
		if err := render(e, a, xs.Arg(), b.Arg(), laze.Arg{Stream: io.Discard}); !errors.Is(err, laze.ErrTooLarge) {
			t.Errorf("a list of %d blocks: %v, want too large", n, err)
		}
	}
}

// A sink that a render passes on to a func ends with the call of the func. Host code that keeps it can't write to
// the page later, from a call that was given no sink.
func TestSinkPassedOnEnds(t *testing.T) {
	decls := `"h":{"$type":"interface","part":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}},"text":{"$type":"func","result":"string"}}`
	var kept io.Writer
	var late error
	e := lazetest.Must(exportMain(t, decls, "{{ h.part() }}, {{ h.text() }}", func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
		if member == 1 {
			_, late = io.WriteString(kept, "late")
			return text(a, "text")
		}
		kept = args[0].Stream.(io.Writer)
		_, err := io.WriteString(kept, "part")
		return 0, err
	}))
	var out strings.Builder
	if err := render(e, lazetest.Arena(), laze.Arg{Stream: &out}); err != nil || late == nil || out.String() != "part, text" {
		t.Errorf("%q, %v, and the late write: %v", &out, err, late)
	}
}
