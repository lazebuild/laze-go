package lazeprogram_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"weak"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// The renders of a chain of sets, each calling the next, share the max of one Work. So the longest text
// each can pass on is a share of it, the same in a new Work as in one that rendered before, and all their buffers, as they grow, take a few times the max.
func TestNestedSetsShareOneMemory(t *testing.T) {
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
		in, err := lazeprogram.Instantiate(ctx, &laze.Work{Memory: make([]byte, 1<<20)}, set, impls...)
		if err != nil {
			t.Fatal(err)
		}
		next, _ = in.Export("i")
	}
	list := next.Interface().ParamType(0, 0)
	fits := func(work *laze.Work, n int) bool {
		var x laze.Arena
		v, err := new(lazejson.Codec).Unmarshal(list, []byte(`["`+strings.Repeat("x", n)+`"]`), &x)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		switch err := render(next, work, laze.Arg{Kind: laze.ArgList, List: v.View.List(0)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)}); {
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
	// Each set but the last holds the text twice: as it built it and in the argument it wrote. Up to half of
	// the memory is what the sets hold beside it.
	work := laze.Work{Memory: make([]byte, most)}
	const share = most / (2 * (sets - 1))
	for n, want := range map[int]bool{100: true, share / 2: true, share: false, 2 * share: false} {
		// Also in a Work that another render ran out of memory in.
		for range 2 {
			if got := fits(&work, n); got != want {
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
type answer func(work *laze.Work, member uint32, args []laze.Arg, out laze.View) error

// fn is an implementation whose calls answer gives.
type fn struct {
	iface laze.Interface
	answer
}

func (f *fn) Interface() laze.Interface { return f.iface }

func (f *fn) Height() uint32 { return 0 }

func (f *fn) Call(_ context.Context, work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	return f.answer(work, member, args, out)
}

// putText writes text at out.
func putText(out laze.View, text string) error {
	s, err := out.Arena.NewString(text)
	if err != nil {
		return err
	}
	out.PutStr(0, s)
	return nil
}

// exportMain compiles a set of the package example:set, which declares decls beside an interface page
// with a func main, and a world that imports the interface h and exports page. Its one source defines
// main as body. It returns page, with h implemented by answer.
func exportMain(t testing.TB, decls, body string, answer answer) (*lazeprogram.Export, error) {
	t.Helper()
	doc := `{"$schema":"laze:schema","$package":"example:set",` + decls + `,"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	pkg, set := loadSet(t, nil, doc, "{% define main %}\n"+body+"{% end %}")
	h, _ := pkg.Interface("h")
	in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, &fn{h, answer})
	if err != nil {
		return nil, err
	}
	e, _ := in.Export("page")
	return e, nil
}

// renderMain renders the func main of exportMain to out in work.
func renderMain(t *testing.T, decls, body string, answer answer, work *laze.Work, out io.Writer) error {
	t.Helper()
	e, err := exportMain(t, decls, body, answer)
	if err != nil {
		return err
	}
	return render(e, work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(out)})
}

// render calls the first func of e with args in work.
func render(e *lazeprogram.Export, work *laze.Work, args ...laze.Arg) error {
	return laze.Call(context.Background(), e, work, 0, args, laze.View{})
}

// An argument with no room in the Work stops the render too_large before host code runs.
func TestArgumentWithoutRoomStops(t *testing.T) {
	decls := `"strs":{"$type":"list","of":"string"},"h":{"$type":"interface","f":{"$type":"func","params":{"x":"strs"},"result":"u32"}}`
	called := false
	answer := func(*laze.Work, uint32, []laze.Arg, laze.View) error {
		called = true
		return nil
	}
	long := `"` + strings.Repeat("b", 20_000) + `"`
	body := "{{ h.f([" + strings.Repeat(long+",", 3) + long + "]) }}"
	var got strings.Builder
	if err := renderMain(t, decls, body, answer, &laze.Work{Memory: make([]byte, 1<<20)}, &got); got.String() != "0" || err != nil || !called {
		t.Fatalf("%q, %v, called %v", &got, err, called)
	}
	called = false
	if err := renderMain(t, decls, body, answer, &laze.Work{Memory: make([]byte, 60_000)}, io.Discard); !errors.Is(err, laze.ErrTooLarge) || called {
		t.Errorf("%v, called %v", err, called)
	}
}

// allocsIn returns how many times run allocates in a Work that nothing ran in.
func allocsIn(t *testing.T, size int, run func(work *laze.Work) error) float64 {
	t.Helper()
	memory, work := make([]byte, size), new(laze.Work)
	return testing.AllocsPerRun(10, func() {
		clear(memory)
		*work = laze.Work{Memory: memory}
		if err := run(work); err != nil {
			t.Fatal(err)
		}
	})
}

// An operation takes all of its memory from its Work, which the caller made, from its first run on.
func TestWorkIsAllTheMemory(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"x":"string","out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`
	_, set := loadSet(t, nil, doc, "{% define main %}{{ strings.quote(x.upperAscii().replace('A', 'bé')).trim().split('b').join('c').substring(9) }}{% end %}")
	in := lazetest.Must(lazeprogram.Instantiate(context.Background(), new(laze.Work), set))
	builtins, _ := in.Export("page")
	text := []laze.Arg{{Kind: laze.ArgText, Bytes: bytes.Repeat([]byte("a"), 1000)}, {Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}}

	// A result in memory, and an object copied into an argument.
	decls := `"point":{"$type":"record","x":"u32","name":"string"},"points":{"$type":"list","of":"point"},
		"h":{"$type":"interface","at":{"$type":"func","result":"point"},"count":{"$type":"func","params":{"ps":"points"},"result":"u32"}}`
	calls := lazetest.Must(exportMain(t, decls, "{{ h.at().name }}{{ h.count([h.at(), h.at()]) }}", func(_ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
		if member == 1 {
			out.PutU32(0, args[0].List.Len())
			return nil
		}
		return putText(out.At(4), "a name of more than a few bytes")
	}))
	sets := chain(t, "xxxx", "a{{ ui.ui.pad() }}{{ size(ui.ui.pad()) }}")
	sink := []laze.Arg{{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}}

	rules := lazetest.Must(lazeprogram.NewRules(hello.TypeUser))
	user := lazetest.Must(hello.NewUser(new(laze.Arena))).VALUE()
	const json = `{"name":"Ada Lovelace"}`
	var codec lazejson.Codec
	var arena laze.Arena
	reader := strings.NewReader("")
	for _, c := range []struct {
		name string
		run  func(work *laze.Work) error
	}{
		{"check", func(work *laze.Work) error {
			for _, err := range rules.Check(work, user) {
				if err != nil {
					return err
				}
			}
			return nil
		}},
		{"builtins", func(work *laze.Work) error { return render(builtins, work, text...) }},
		{"host calls", func(work *laze.Work) error { return render(calls, work, sink...) }},
		{"calls between sets", func(work *laze.Work) error { return render(sets, work, sink...) }},
		{"write JSON", func(work *laze.Work) error { return codec.MarshalWrite(io.Discard, work, user) }},
		{"read JSON", func(work *laze.Work) error {
			reader.Reset(json)
			arena.Reset()
			_, err := codec.UnmarshalRead(hello.TypeUser, reader, work, &arena)
			return err
		}},
	} {
		if n := allocsIn(t, 64<<10, c.run); n != 0 {
			t.Errorf("%s: %v allocations", c.name, n)
		}
		if err := c.run(&laze.Work{Memory: make([]byte, 8)}); !errors.Is(err, laze.ErrTooLarge) {
			t.Errorf("%s in 8 bytes: %v, want too large", c.name, err)
		}
	}
}

// Text that is not UTF-8 is not a string argument. A render that took it would write bytes that an
// earlier render left in the Work.
func TestTextArgumentNotUTF8(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","page":{"$type":"interface","main":{"$type":"func","params":{"x":"string","out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","exports":["page"]}}`
	_, set := loadSet(t, nil, doc, "{% define main %}{{ strings.quote(x) }}{% end %}")
	in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	var out strings.Builder
	args := []laze.Arg{{Kind: laze.ArgText, Bytes: []byte("\xff\xff")}, {Kind: laze.ArgSink, Sink: laze.MakeSink(&out)}}
	want := "call_failed: page.main's argument x: text that is not UTF-8"
	if err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, args...); err == nil || err.Error() != want || out.Len() != 0 {
		t.Errorf("render: %v after %q, want %s", err, &out, want)
	}
	want = "call_failed: an argument is not valid: text that is not UTF-8"
	if err := e.Interface().CheckArgs(0, args, &laze.Work{Memory: make([]byte, 1<<20)}); err == nil || err.Error() != want {
		t.Errorf("CheckArgs: %v, want %s", err, want)
	}
}

// A result that is not a value of its type fails its call.
func TestInvalidResults(t *testing.T) {
	decls := `"h":{"$type":"interface","b":{"$type":"func","result":"bool"},"s":{"$type":"func","result":"string"},"l":{"$type":"func","result":{"$type":"list","of":"s64"}},"f":{"$type":"func","result":"rights"}},"rights":{"$type":"flags","flags":["on"]}`
	// A bool of 2, flags with a bit past the last, and a string and a list of 5 where the arena holds
	// nothing.
	answer := func(_ *laze.Work, member uint32, _ []laze.Arg, out laze.View) error {
		switch member {
		case 0, 3:
			out.PutU8(0, 2)
		default:
			out.PutU32(0, 1<<20)
			out.PutU32(4, 5)
		}
		return nil
	}
	for _, c := range []struct{ call, want string }{
		{"h.b() ? 1 : 2", "2:4: call_failed: h.b: its result is not a value of its type"},
		{"h.s()", "2:4: call_failed: h.s: its result is not valid: out_of_bounds at offset 1048576"},
		{"size(h.l())", "2:9: call_failed: h.l: its result is not valid: out_of_bounds at offset 1048576"},
		{"h.f().on ? 1 : 2", "2:4: call_failed: h.f: its result is not valid: bad_flags at offset 8"},
	} {
		err := renderMain(t, decls, "{{ "+c.call+" }}", answer, &laze.Work{Memory: make([]byte, 1<<20)}, io.Discard)
		if err == nil || err.Error() != "call_failed: s.tmpl:"+c.want {
			t.Errorf("%s: %v, want %s", c.call, err, c.want)
		}
	}
	// A value whose bits are no value of its type fails the instance.
	err := renderMain(t, `"h":{"$type":"interface","v":"bool"}`, "{{ h.v ? 1 : 2 }}", answer, &laze.Work{Memory: make([]byte, 1<<20)}, io.Discard)
	if want := "the value h.v: it is not valid: bad_bool at offset 8"; err == nil || err.Error() != want {
		t.Errorf("%v, want %s", err, want)
	}
}

// A host whose result does not fit the arena it writes in fails with ErrTooLarge, which stops the
// render too_large.
func TestResultWithoutRoomStops(t *testing.T) {
	decls := `"strs":{"$type":"list","of":"string"},"h":{"$type":"interface","f":{"$type":"func","result":"strs"}}`
	answer := func(_ *laze.Work, _ uint32, _ []laze.Arg, out laze.View) error {
		l, err := out.Arena.NewList(2, 8, 4)
		if err != nil {
			return err
		}
		out.PutList(0, l)
		for i, x := range []string{"a", strings.Repeat("b", 100_000)} {
			if err := putText(l.Index(uint32(i), 8), x); err != nil {
				return err
			}
		}
		return nil
	}
	var got strings.Builder
	if err := renderMain(t, decls, "{{ size(h.f()[1]) }}", answer, &laze.Work{Memory: make([]byte, 1<<20)}, &got); got.String() != "100000" || err != nil {
		t.Fatalf("%q, %v", &got, err)
	}
	if err := renderMain(t, decls, "{{ size(h.f()[1]) }}", answer, &laze.Work{Memory: make([]byte, 60_000)}, io.Discard); !errors.Is(err, laze.ErrTooLarge) {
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
		in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, impls...)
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
	run := func(e *lazeprogram.Export, bytes uint64, output uint32) (string, error) {
		work := laze.Work{Memory: make([]byte, 1<<20), Limits: laze.Limits{Steps: 1 << 30, Bytes: bytes, Output: output, Depth: 64}}
		var out strings.Builder
		err := render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)})
		return out.String(), errors.Unwrap(err)
	}
	// The value takes 8 bytes and its own.
	value := chain(t, "xxxx", "{{ size(ui.ui.pad()) }}")
	for bytes := uint64(0); bytes <= 12; bytes++ {
		switch out, err := run(value, bytes, 1<<20); {
		case bytes == 12 && (err != nil || out != "4"):
			t.Errorf("%d bytes: %q, %v", bytes, out, err)
		case bytes < 12 && (err == nil || err.Error() != "s.tmpl:1:21: memory_limit"):
			t.Errorf("%d bytes: %v, want memory_limit", bytes, err)
		}
	}
	streamed := chain(t, "xxxx", "a{{ ui.ui.pad() }}")
	if out, err := run(streamed, 0, 5); out != "axxxx" || err != nil {
		t.Errorf("%q, %v", out, err)
	}
	if _, err := run(streamed, 0, 4); err == nil || err.Error() != "s.tmpl:1:22: the output is larger than 4 bytes" {
		t.Errorf("%v", err)
	}
}

// Each render has all of its Work's limits, those for untrusted values if it has none, and Spent adds up
// what they spent. One step less than a render spends stops it, with its place.
func TestLimits(t *testing.T) {
	e := chain(t, "xxxx", "{{ size(ui.ui.pad()) }}")
	work := laze.Work{Memory: make([]byte, 1<<20)}
	run := func() error {
		work.Spent = laze.Spent{}
		return render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)})
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	want := work.Spent
	work.Limits = laze.UntrustedLimits(0)
	work.Limits.Steps = want.Steps
	for range 2 {
		if err := run(); err != nil || work.Spent != want || want.Steps == 0 {
			t.Fatalf("%v, spent %v, want %v", err, work.Spent, want)
		}
	}
	if err := render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}); err != nil || work.Spent != (laze.Spent{Steps: 2 * want.Steps, Bytes: 2 * want.Bytes}) {
		t.Errorf("%v, spent %v in two renders, want twice %v", err, work.Spent, want)
	}
	work.Limits.Steps--
	var limit laze.Limit
	var re *lazeprogram.RenderError
	if err := run(); !errors.As(err, &limit) || limit != laze.CostLimit || !errors.As(err, &re) || re.Line != 1 || err.Error() != "cost_limit" {
		t.Errorf("one step less: %v", err)
	}
}

// What host code spends in the Work of its call counts as the render's, also past what the render had
// left, and if the call panics.
func TestHostCodeSpendsTheRendersLimits(t *testing.T) {
	user := lazetest.Must(hello.NewUser(new(laze.Arena))).VALUE()
	rules := lazetest.Must(lazeprogram.NewRules(hello.TypeUser))
	check := func(work *laze.Work) error {
		for _, err := range rules.Check(work, user) {
			if err != nil {
				return err
			}
		}
		return nil
	}
	spend := func(checks int, panics bool, limits laze.Limits) (spent laze.Spent, err error) {
		work := laze.Work{Memory: make([]byte, 1<<20), Limits: limits}
		defer func() {
			if (recover() != nil) != panics {
				t.Errorf("panics: want %v", panics)
			}
			spent = work.Spent
		}()
		err = renderMain(t, `"h":{"$type":"interface","f":{"$type":"func","result":"bool"}}`, "{{ h.f() ? 1 : 0 }}", func(work *laze.Work, _ uint32, _ []laze.Arg, _ laze.View) error {
			for range checks {
				if err := check(work); err != nil {
					return err
				}
			}
			if panics {
				panic("host code")
			}
			return nil
		}, &work, io.Discard)
		return
	}
	one := laze.Work{Memory: make([]byte, 1<<20)}
	if err := check(&one); err != nil {
		t.Fatal(err)
	}
	steps := one.Spent.Steps
	idle, err := spend(0, false, laze.Limits{})
	if err != nil || steps == 0 {
		t.Fatal(steps, err)
	}
	if got, err := spend(2, false, laze.Limits{}); err != nil || got.Steps != idle.Steps+2*steps || got.Bytes != idle.Bytes+2*one.Spent.Bytes {
		t.Errorf("%v, spent %v, want %v and twice %v", err, got, idle, one.Spent)
	}
	if got, _ := spend(2, true, laze.Limits{}); got.Steps < 2*steps {
		t.Errorf("a call that panics: spent %v, want at least twice %v", got, one.Spent)
	}
	// Two checks that each fit what the render has left, but not together, then one that does not fit.
	limits := laze.UntrustedLimits(0)
	for _, x := range []struct {
		limit uint64
		least uint64
	}{{2*steps - 1, 2 * steps}, {steps - 1, steps - 1}} {
		limits.Steps = x.limit
		if got, err := spend(2, false, limits); err == nil || err.Error() != "cost_limit" || got.Steps < x.least {
			t.Errorf("a limit of %d: %v, spent %v, want at least %d", x.limit, err, got, x.least)
		}
	}
}

// What a call holds is within the Memory of the render's Work: its result, or what it writes when its call
// is a value, with the memory it works in.
func TestCallsHoldWhatTheWorkAllows(t *testing.T) {
	const most = 1 << 20
	fill := func(a *laze.Arena) uint32 {
		n := uint32(1 << 10)
		for {
			if _, err := a.New(n, 1); err != nil {
				return a.Len()
			}
		}
	}
	var result, max uint32
	answer := func(work *laze.Work, _ uint32, _ []laze.Arg, out laze.View) error {
		result, max = fill(out.Arena), uint32(len(work.Memory))
		return nil
	}
	decls := `"h":{"$type":"interface","f":{"$type":"func","result":"bool"}}`
	if err := renderMain(t, decls, "{{ h.f() ? 1 : 0 }}", answer, &laze.Work{Memory: make([]byte, most)}, io.Discard); err != nil || max == 0 || result+max > most {
		t.Errorf("%v, a result of %d bytes and a work of %d", err, result, max)
	}

	written := 0
	answer = func(_ *laze.Work, _ uint32, args []laze.Arg, _ laze.View) error {
		for {
			if _, err := args[0].Sink.Write(make([]byte, 1<<10)); err != nil {
				return err
			}
			written += 1 << 10
		}
	}
	decls = `"h":{"$type":"interface","f":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}}`
	limits := laze.Limits{Steps: 1 << 30, Bytes: laze.MaxLimitBytes, Output: 1 << 30, Depth: 64}
	if err := renderMain(t, decls, "{{ size(h.f()) }}", answer, &laze.Work{Memory: make([]byte, most), Limits: limits}, io.Discard); !errors.Is(err, laze.ErrTooLarge) || written > most {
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
	link, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set)).Export("ui")
	_, set = loadSetIn(t, lazeschema.HTML, docs, top, `{% define main %}<p>{{ ui.ui.link('javascript:x') }}</p>{% end %}`)
	e, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, link)).Export("top")
	var out strings.Builder
	if err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)}, laze.Arg{Kind: laze.ArgValues}); err != nil || out.String() != `<p><a href="about:invalid#laze"></a></p>` {
		t.Errorf("%q, %v", &out, err)
	}
}

// writes is a sink that keeps the longest write.
type writes int

func (w *writes) Write(b []byte) (int, error) {
	*w = max(*w, writes(len(b)))
	return len(b), nil
}

// What host code writes at once reaches the render's sink in writes of at most Chunk bytes.
func TestCallWritesChunks(t *testing.T) {
	decls := `"h":{"$type":"interface","f":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}}`
	var most writes
	err := renderMain(t, decls, "{{ h.f() }}", func(_ *laze.Work, _ uint32, args []laze.Arg, _ laze.View) error {
		n, err := args[0].Sink.Write(make([]byte, 100_000))
		if n != 100_000 {
			t.Errorf("wrote %d bytes", n)
		}
		return err
	}, &laze.Work{Memory: make([]byte, 1<<20)}, &most)
	if err != nil || most != lazeprogram.Chunk {
		t.Errorf("%v, a write of %d bytes", err, most)
	}
}

// The error of host code is found in that of the render.
func TestCallCause(t *testing.T) {
	err := renderMain(t, `"h":{"$type":"interface","f":{"$type":"func","result":"bool"}}`, "{{ h.f() ? 1 : 0 }}",
		func(*laze.Work, uint32, []laze.Arg, laze.View) error { return context.Canceled }, &laze.Work{Memory: make([]byte, 1<<20)}, io.Discard)
	if !errors.Is(err, context.Canceled) || !strings.HasSuffix(err.Error(), "call_failed: h.f: context canceled") {
		t.Error(err)
	}
}

// A Work holds nothing of a render that ended, also if host code panicked.
func TestWorkHoldsNoValues(t *testing.T) {
	decls := `"r":{"$type":"record","x":"string"},"h":{"$type":"interface","v":"r","f":{"$type":"func","params":{"x":"r"},"result":"bool"}}`
	for _, panics := range []bool{false, true} {
		work := laze.Work{Memory: make([]byte, 1<<20)}
		held := func() weak.Pointer[laze.Arena] {
			var arena *laze.Arena
			defer func() { recover() }()
			e := lazetest.Must(exportMain(t, decls, "{{ h.f(h.v) ? 1 : 0 }}", func(_ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
				if member == 0 {
					return putText(out, "a value")
				}
				arena = args[0].Value.Arena
				if panics {
					panic("host code")
				}
				return nil
			}))
			func() {
				defer func() { recover() }()
				render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)})
			}()
			return weak.Make(arena)
		}()
		runtime.GC()
		if held.Value() != nil {
			t.Errorf("panics %v: the Work keeps an argument", panics)
		}
		runtime.KeepAlive(&work)
	}
}

// An object is an argument of a type without a name: the option of its type, and a list of the same
// anonymous record.
func TestObjectArguments(t *testing.T) {
	decls := `"point":{"$type":"record","x":"u8"},"points":{"$type":"list","of":{"$type":"record","x":"u8"}},
		"h":{"$type":"interface","at":{"$type":"func","result":"point"},"list":{"$type":"func","result":"points"},
		"some":{"$type":"func","params":{"p":{"$type":"option","of":"point"}},"result":"u32"},"count":{"$type":"func","params":{"ps":"points"},"result":"u32"}}`
	var out strings.Builder
	err := renderMain(t, decls, "{{ h.some(optional.of(h.at())) }} {{ h.count([h.list()[0]]) }}", func(_ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
		switch member {
		case 0:
			out.PutU8(0, 7)
		case 1:
			l, err := out.Arena.NewList(1, 1, 1)
			if err != nil {
				return err
			}
			l.Index(0, 1).PutU8(0, 8)
			out.PutList(0, l)
		case 2:
			out.PutU32(0, uint32(args[0].Value.U8(0))*10+uint32(args[0].Value.U8(1)))
		case 3:
			out.PutU32(0, args[0].List.Len()*10+uint32(args[0].List.Index(0, 1).U8(0)))
		}
		return nil
	}, &laze.Work{Memory: make([]byte, 1<<20)}, &out)
	if err != nil || out.String() != "17 18" {
		t.Errorf("%q, %v", &out, err)
	}
}

// The error of a value that fails is found in that of Instantiate.
func TestValueErrors(t *testing.T) {
	for _, want := range []error{laze.CostLimit, laze.ErrTooLarge, errors.New("gone")} {
		_, err := exportMain(t, `"h":{"$type":"interface","v":"bool"}`, "{{ h.v ? 1 : 2 }}", func(*laze.Work, uint32, []laze.Arg, laze.View) error { return want })
		if !errors.Is(err, want) || err.Error() != "the value h.v: "+want.Error() {
			t.Errorf("%v, want %v", err, want)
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
	in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, &fn{h, func(_ *laze.Work, _ uint32, args []laze.Arg, out laze.View) error {
		return putText(out, args[0].List.Index(0, 8).Str(0).String())
	}})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	var a laze.Arena
	v, err := new(lazejson.Codec).Unmarshal(strs, []byte(`["`+strings.Repeat("x", 1000)+`"]`), &a)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("x", 2000) + ";" + strings.Repeat("x", 1000)
	work := laze.Work{Memory: make([]byte, 1<<20)}
	for range 2 {
		var out strings.Builder
		err := render(e, &work, laze.Arg{Kind: laze.ArgList, List: v.View.List(0)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)})
		if err != nil || out.String() != want {
			t.Errorf("%d bytes, want %d, %v", out.Len(), len(want), err)
		}
	}
}

// The code that an operation runs may use its Work: a sink, and the body of a loop over violations.
func TestWorkInUse(t *testing.T) {
	work := laze.Work{Memory: make([]byte, 1<<20)}
	page := chain(t, "xxxx", "a{{ ui.ui.pad() }}{{ size(ui.ui.pad()) }}")
	rules := lazetest.Must(lazeprogram.NewRules(hello.TypeUser))
	user := lazetest.Must(hello.NewUser(new(laze.Arena))).VALUE()
	violations := func(body func()) (got []string) {
		for v, err := range rules.Check(&work, user) {
			if body(); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprint(v.Path(), ": ", v.Message))
		}
		return got
	}
	render := func(sink io.Writer) {
		if err := render(page, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(sink)}); err != nil {
			t.Fatal(err)
		}
	}
	want := violations(func() {})
	use := func() {
		clear(work.Memory)
		if got := violations(func() {}); len(got) == 0 || !slices.Equal(got, want) {
			t.Errorf("a check in use of its Work: %q, want %q", got, want)
		}
		var out strings.Builder
		render(&out)
		if out.String() != "axxxx4" {
			t.Errorf("a render in use of its Work: %q", &out)
		}
	}
	var out strings.Builder
	render(writerFunc(func(b []byte) (int, error) { use(); return out.Write(b) }))
	if out.String() != "axxxx4" {
		t.Errorf("a render whose sink uses its Work: %q", &out)
	}
	if got := violations(use); !slices.Equal(got, want) {
		t.Errorf("a check whose loop uses its Work: %q, want %q", got, want)
	}
	out.Reset()
	sink := writerFunc(func(b []byte) (int, error) { use(); return out.Write(b) })
	if err := new(lazejson.Codec).MarshalWrite(sink, &work, user); err != nil || out.String() != `{"name":""}` {
		t.Errorf("an encoding whose sink uses its Work: %q, %v", &out, err)
	}
	if len(work.Memory) != 1<<20 {
		t.Errorf("the Work has %d bytes after", len(work.Memory))
	}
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

// A sink that fails ends the render with its error, from the render's own write and from one of a set it
// calls.
func TestSinkErrorEndsRender(t *testing.T) {
	want := errors.New("the client is gone")
	e := chain(t, "xxxx", "a{{ ui.ui.pad() }}b")
	for n := range 4 {
		err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&failing{n, want})})
		if n < 3 && (!errors.Is(err, want) || err.Error() != "refused: the client is gone") || n == 3 && err != nil {
			t.Errorf("after %d writes: %v", n, err)
		}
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
	answer := func(_ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
		name := iface.MemberName(member)
		if v, ok := json[name]; ok {
			ty, _ := iface.MemberType(member)
			x, err := new(lazejson.Codec).Unmarshal(ty, []byte(v), new(laze.Arena))
			if err != nil {
				return err
			}
			return laze.CopyAt(out, x)
		}
		if err := iface.CheckArgs(member, args, &laze.Work{Memory: make([]byte, 1<<20)}); err != nil {
			return err
		}
		p, ages, n, b := args[0].List, args[1].List, args[2].Value, args[3].List
		s := fmt.Sprint(p.Len(), p.Index(p.Len()-1, 1).U8(0), ages.Index(0, 12).Str(0), ages.Index(0, 12).U32(8), n.U8(0), b.Index(0, 8).List(0).Bytes())
		return putText(out, s)
	}
	doc := `{"$schema":"laze:schema","$package":"example:set",` + decls + `,"page":{"$type":"interface","main":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}},"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	for _, c := range []struct{ call, want string }{
		{"h.f(h.points, h.ages, h.next, [h.blob])", "2 2 ada 36 7 [3 4]"},
		{"h.f([h.points[0]], {'bob': 5u}, h.points[1], [h.blob, h.blob])", "1 1 bob 5 2 [3 4]"},
	} {
		pkg, set := loadSet(t, nil, doc, "{% define main %}{{ "+c.call+" }}{% end %}")
		iface, _ = pkg.Interface("h")
		in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, &fn{iface, answer})
		if err != nil {
			t.Fatal(err)
		}
		e, _ := in.Export("page")
		var out strings.Builder
		if err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)}); err != nil || out.String() != c.want {
			t.Errorf("%s: %q, %v, want %q", c.call, &out, err, c.want)
		}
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
	answer := func(_ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
		if err := iface.CheckArgs(member, args, &laze.Work{Memory: make([]byte, 1<<20)}); err != nil {
			return err
		}
		c, n := args[0].Value, args[1].List.Index(0, 8)
		if got := []uint8{c.U8(0), c.U8(1), c.U8(2)}; !bytes.Equal(got, []byte{7, 8, 9}) || n.U32(0) != 1 || n.U32(4) != 0 {
			t.Errorf("%v and a string at (%d, %d), want [7 8 9] and (1, 0)", got, n.U32(0), n.U32(4))
		}
		out.PutU8(0, 1)
		return nil
	}
	in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, &fn{iface, answer})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := in.Export("page")
	args := []laze.Arg{{Kind: laze.ArgBytes, Bytes: []byte{7, 8, 9}}, {Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}}
	if err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, args...); err != nil {
		t.Fatal(err)
	}
}
