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
	"laze.build/laze/lazehtml"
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
		in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, impls...)
		if err != nil {
			t.Fatal(err)
		}
		next, _ = in.Export("i")
	}
	return next
}

// The renders of a chain of sets, each calling the next, share the Memory of one Work. So the longest text
// that each can pass on is a share of it, whatever rendered there before.
func TestNestedSetsShareOneMemory(t *testing.T) {
	const sets = 16
	const most = 1 << 20
	bodies := slices.Repeat([]string{"{{ n.i.f([x[0] + 'y']) }}"}, sets)
	bodies[sets-1] = "{{ size(x[0]) }}"
	next := nested(t, `"x":{"$type":"list","of":"string"},`, bodies...)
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

// A render with any length of Memory writes what one with plenty writes, or fails with ErrTooLarge. Once it
// fits, it fits in 1 KiB more and any length past that. The code that it calls fills all the memory that it
// is lent.
func TestEveryMemory(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","$use":{"html":"laze:html"},
		"user":{"$type":"record","name":"string","tags":{"$type":"map","key":"string","value":"u32"},"by":{"$type":"option","of":"string"}},
		"entries":{"$type":"record","es":"kvs"},"kvs":{"$type":"list","of":"entry","$json":{"entries":true}},"entry":{"$type":"record","k":"string","v":"u32"},
		"h":{"$type":"interface","user":{"$type":"func","params":{"i":"u32"},"result":"user"},"text":{"$type":"func","params":{"s":"string"},"result":"string"},
			"count":{"$type":"func","params":{"us":{"$type":"list","of":"user"}},"result":"u32"},
			"part":{"$type":"func","params":{"out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"n":"u32","es":"entries","out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	var iface laze.Interface
	fill := func(work *laze.Work) {
		b := work.Memory[:cap(work.Memory)]
		for i := range b {
			b[i] = 0xff
		}
	}
	answer := func(work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
		defer fill(work)
		fill(work)
		switch iface.MemberName(member) {
		case "user":
			name := strings.Repeat("aé<", int(args[0].Bits))
			user, _ := iface.MemberType(member)
			v, err := new(lazejson.Codec).Unmarshal(user, []byte(`{"name":"`+name+`","tags":{"b":2,"a":1},"by":"`+name+`"}`), new(laze.Arena))
			if err != nil {
				return err
			}
			return laze.CopyAt(out, v)
		case "text":
			return putText(out, string(args[0].Bytes)+"!")
		case "count":
			out.PutU32(0, args[0].List.Len())
			return nil
		}
		for range 3 {
			if _, err := args[0].Sink.Write([]byte("<b>part</b>")); err != nil {
				return err
			}
			fill(work)
		}
		return nil
	}
	var entries []string
	for i := range 100 {
		entries = append(entries, fmt.Sprintf(`"k%03d":%d`, 100-i, i))
	}
	for _, body := range []string{
		strings.Repeat("text ", 1800) + "{{ h.user(n).name }}{{ h.text('a') }}",
		"{% let u = h.user(n) %}{{ u.name }}{{ u.name }}{{ u.name }}{{ strings.quote(u.name) }}{{ u.by.value() }}",
		"{% let a = h.user(n) %}{% let b = h.user(n + 1u) %}{{ a.name }}{{ b.name + a.name }}{{ h.count([a, b, a]) }}{{ h.part() }}{{ h.text(b.name) }}",
		"{% for i in [1u, 2u, 3u, 4u, 5u] %}{{ h.user(i).name }}<a href=\"{{ h.text('javascript:x') }}\">{% let p = h.part() %}{{ p }}{{ p }}</a>{% end %}",
		"{{ h.text('') }}<script type=\"application/json\">{{ es }}</script>",
		"{% let u = h.user(n) %}<script type=\"application/json\">{{ [u.name, u.name, u.name] }}</script><script type=\"application/json\">{{ u }}</script>",
	} {
		pkg, set := loadSetIn(t, lazeschema.HTML, nil, doc, "{% define main %}"+body+"{% end %}")
		iface, _ = pkg.Interface("h")
		in := lazetest.Must(lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, &fn{iface, answer}))
		e, _ := in.Export("page")
		es, _ := pkg.Lookup("entries")
		x := lazetest.Must(new(lazejson.Codec).Unmarshal(es, []byte(`{"es":{`+strings.Join(entries, ",")+`}}`), new(laze.Arena)))
		run := func(size int) (string, error) {
			work := laze.Work{Memory: make([]byte, size)}
			var out strings.Builder
			sink := writerFunc(func(b []byte) (int, error) { defer fill(&work); return out.Write(b) })
			reports := laze.ValuesFunc(func(v laze.View) error {
				defer fill(&work)
				out.WriteString(lazehtml.Report{VIEW: v}.String())
				return nil
			})
			err := render(e, &work, laze.Arg{Kind: laze.ArgScalar, Bits: 700}, laze.Arg{Kind: laze.ArgValue, Value: x.View},
				laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(sink)}, laze.Arg{Kind: laze.ArgValues, Sink: laze.Sink{Values: reports}})
			return out.String(), err
		}
		want, err := run(1 << 22)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		fits := 0
		for size := 0; size < 100_000; size += 16 + size/64&^15 {
			switch got, err := run(size); {
			case err == nil && got != want:
				t.Fatalf("%s: other output in %d bytes", body, size)
			case err == nil && fits == 0:
				fits = size
			case err != nil && (!errors.Is(err, laze.ErrTooLarge) || fits > 0 && size > fits+1024):
				t.Fatalf("%s: %v in %d bytes, but it fits in %d", body, err, size, fits)
			}
		}
		if fits == 0 {
			t.Errorf("%s: it never fits", body)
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
	if err := e.Interface().CheckArgs(&laze.Work{Memory: make([]byte, 1<<20)}, 0, args); err == nil || err.Error() != want {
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
		{"h.f().on ? 1 : 2", "2:4: call_failed: h.f: its result is not valid: bad_flags at offset 16"},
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
	// Also through the Sink of code between.
	for _, reports := range []laze.Values{nil, new(laze.Sink)} {
		var out strings.Builder
		if err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)}, laze.Arg{Kind: laze.ArgValues, Sink: laze.Sink{Values: reports}}); err != nil || out.String() != `<p><a href="about:invalid#laze"></a></p>` {
			t.Errorf("%q, %v", &out, err)
		}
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

// A value that a set imports takes no more than the Work that Instantiate reads it in.
func TestLargeValue(t *testing.T) {
	size := 0
	value := func() error {
		_, err := exportMain(t, `"h":{"$type":"interface","v":"string"}`, "{{ h.v }}", func(_ *laze.Work, _ uint32, _ []laze.Arg, out laze.View) error {
			return putText(out, strings.Repeat("a", size))
		})
		return err
	}
	for _, c := range []struct {
		size int
		want error
	}{{500_000, nil}, {600_000, laze.ErrTooLarge}} {
		if size = c.size; !errors.Is(value(), c.want) {
			t.Errorf("a value of %d bytes: %v, want %v", size, value(), c.want)
		}
	}
}

// Host code that appends to its arguments changes nothing but its own.
func TestHostCodeAppends(t *testing.T) {
	decls := `"bytes":{"$type":"list","of":"u8"},"h":{"$type":"interface","s":{"$type":"func","params":{"s":"string"},"result":"string"},"b":{"$type":"func","params":{"b":"bytes"},"result":"u32"},"n":{"$type":"func","params":{"n":"u32","m":"u32"},"result":"u32"}}`
	body := "{% let a = h.s('a constant') %}{% let b = h.s('another') %}{{ h.s(a) }}{{ h.s(b) }}{{ a }}{{ b }}{{ h.b([1u, 2u]) }}{{ h.n(1u, 2u) }} and text"
	want := ""
	for _, appends := range []bool{false, true} {
		var second *lazeprogram.Export
		e := lazetest.Must(exportMain(t, decls, body, func(work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
			if appends {
				_ = append(args[0].Bytes, "XXXXXXXXXXXXXXXXXXXXXXXX"...)
				more := append(args, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&failing{0, io.EOF})})
				last := &more[len(args)]
				if err := laze.Call(context.Background(), second, work, 0, []laze.Arg{*last}, laze.View{}); !errors.Is(err, io.EOF) || last.Kind != laze.ArgSink {
					t.Errorf("a call of other code: %v, and its argument is then %v", err, last.Kind)
				}
			}
			switch member {
			case 0:
				return putText(out, string(args[0].Bytes))
			case 1:
				out.PutU32(0, uint32(len(args[0].Bytes)))
			default:
				out.PutU32(0, uint32(args[0].Bits+args[1].Bits))
			}
			return nil
		}))
		second = nested(t, "", "text")
		for range 2 {
			var out strings.Builder
			if err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)}); err != nil {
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
}

// An error shows only the start of a long argument or key.
func TestLongTextInErrors(t *testing.T) {
	decls := `"h":{"$type":"interface","s":{"$type":"func","result":"string"},"c":{"$type":"func","params":{"c":"char"},"result":"u32"}}`
	start := "a" + strings.Repeat("é", 31) + "..."
	for body, want := range map[string]string{
		"{{ h.c(h.s()) }}":      `"` + start + `" is not a char`,
		"{{ {'a': 1}[h.s()] }}": "no such key: " + start,
	} {
		err := renderMain(t, decls, body, func(_ *laze.Work, _ uint32, _ []laze.Arg, out laze.View) error {
			return putText(out, "a"+strings.Repeat("é", 10_000))
		}, &laze.Work{Memory: make([]byte, 1<<20)}, io.Discard)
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

// What ends a render in a chain of sets ends it the same at every depth: an error of its sink, which the
// Sink of the argument then holds, and its output limit.
func TestNestedSinkErrors(t *testing.T) {
	gone := errors.New("the client is gone")
	for sets := 1; sets <= 4; sets++ {
		bodies := slices.Repeat([]string{"a{{ n.i.f() }}b"}, sets)
		bodies[sets-1] = "xxxx"
		e := nested(t, "", bodies...)
		writes := 2*sets - 1
		for n := range writes + 1 {
			args := []laze.Arg{{Kind: laze.ArgSink, Sink: laze.MakeSink(&failing{n, gone})}}
			err := laze.Call(context.Background(), e, &laze.Work{Memory: make([]byte, 1<<20)}, 0, args, laze.View{})
			if n == writes {
				if err != nil {
					t.Errorf("%d sets: %v", sets, err)
				}
			} else if err == nil || err.Error() != "refused: the client is gone" || !errors.Is(err, gone) || args[0].Sink.Err != gone {
				t.Errorf("%d sets after %d writes: %v, and the sink has %v", sets, n, err, args[0].Sink.Err)
			}
		}
		for output := range uint32(4 + 2*(sets-1)) {
			work := laze.Work{Memory: make([]byte, 1<<20), Limits: laze.Limits{Steps: 1 << 20, Bytes: 1 << 20, Output: output, Depth: 64}}
			if err := render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}); !errors.Is(err, laze.OutputLimit) {
				t.Errorf("%d sets with an output of %d bytes: %v", sets, output, err)
			}
		}
	}
}

// What a sink spends in the Work is its render's, also in a set that the render calls, and past the limits
// it stops the render.
func TestSinksSpendTheRendersLimits(t *testing.T) {
	other := nested(t, "", "yy")
	for _, bodies := range [][]string{{"xxxx"}, {"{{ n.i.f() }}", "xxxx"}} {
		e := nested(t, "", bodies...)
		run := func(steps uint64, renders int) (laze.Spent, error) {
			work := laze.Work{Memory: make([]byte, 1<<20), Limits: laze.Limits{Steps: steps, Bytes: 1 << 20, Output: 100, Depth: 64}}
			err := render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(writerFunc(func(b []byte) (int, error) {
				for range renders {
					if err := render(other, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}); err != nil {
						return 0, err
					}
				}
				return len(b), nil
			}))})
			return work.Spent, err
		}
		alone, _ := run(1<<20, 0)
		spent, err := run(1<<20, 3)
		if err != nil || spent.Steps <= alone.Steps {
			t.Errorf("%d sets: %+v, and alone %+v, %v", len(bodies), spent, alone, err)
		}
		if _, err := run(spent.Steps, 3); err != nil {
			t.Errorf("%d sets with what they spend: %v", len(bodies), err)
		}
		if _, err := run(spent.Steps-1, 3); !errors.Is(err, laze.CostLimit) {
			t.Errorf("%d sets with a step less: %v", len(bodies), err)
		}
	}
}

// The code that an operation runs may set Spent to 0 to measure its own. What it takes with Work.Arena is given
// back at the end of each write to a sink and of each round of a loop.
func TestCodeMeasuresItself(t *testing.T) {
	other := nested(t, "", "{{ 'a' + 'b' }}")
	measure := func(work *laze.Work) {
		work.Spent = laze.Spent{}
		if err := render(other, work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}); err != nil || work.Spent.Steps == 0 {
			t.Errorf("spent %+v, %v", work.Spent, err)
		}
		if _, err := work.Arena(8 << 10); err != nil {
			t.Error(err)
		}
	}
	e := lazetest.Must(exportMain(t, `"h":{"$type":"interface","f":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}}`, "a{{ h.f() }}b", func(work *laze.Work, _ uint32, args []laze.Arg, _ laze.View) error {
		measure(work)
		for range 100 {
			if _, err := args[0].Sink.Write([]byte("x")); err != nil {
				return err
			}
		}
		return nil
	}))
	rules := lazetest.Must(lazeprogram.NewRules(hello.TypeUser))
	user := lazetest.Must(hello.NewUser(new(laze.Arena))).VALUE()
	work := laze.Work{Memory: make([]byte, 128<<10)}
	var last laze.Spent
	for i := range 3 {
		before := work.Spent
		sink := writerFunc(func(b []byte) (int, error) { measure(&work); return len(b), nil })
		if err := render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(sink)}); err != nil {
			t.Fatal(err)
		}
		for _, err := range rules.Check(&work, user) {
			if measure(&work); err != nil {
				t.Fatal(err)
			}
		}
		spent := laze.Spent{Steps: work.Spent.Steps - before.Steps, Bytes: work.Spent.Bytes - before.Bytes}
		if i > 0 && spent != last {
			t.Errorf("round %d spent %+v, and the one before %+v", i, spent, last)
		}
		last = spent
	}
}

// The bytes limit of a check is of each rule, and what its loop builds counts for no rule. Spent has all of it.
func TestLoopSpendsBytesOfItsOwn(t *testing.T) {
	l := build(t, `{"$schema":"laze:schema","$package":"example:loop","r":{"$type":"record","s":{"$type":"string","$rules":[
		{"id":"a","message":"a","expression":"this + 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' == ''"},{"id":"b","message":"b","expression":"this + 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' == ''"}]}}}`)
	r, _ := l.Lookup("r")
	rules := lazetest.Must(lazeprogram.NewRules(r))
	v := decode(t, r, `{"s":"x"}`)
	other := nested(t, "", "{{ 'cccccccccccccccccccc' + 'd' }}")
	run := func(bytes uint64, renders int) (laze.Spent, int, error) {
		work := laze.Work{Memory: make([]byte, 1<<20), Limits: laze.Limits{Steps: 1 << 20, Bytes: bytes, Output: 100, Depth: 64}}
		violations := 0
		for _, err := range rules.Check(&work, v) {
			if err != nil {
				return work.Spent, violations, err
			}
			violations++
			for range renders {
				if err := render(other, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}); err != nil {
					return work.Spent, violations, err
				}
			}
		}
		return work.Spent, violations, nil
	}
	alone, _, err := run(1<<20, 0)
	if err != nil || alone.Bytes == 0 {
		t.Fatal(alone, err)
	}
	one, _, _ := run(1<<20, 1)
	three, _, _ := run(1<<20, 3)
	if one.Bytes <= alone.Bytes || three.Bytes-alone.Bytes != 3*(one.Bytes-alone.Bytes) {
		t.Errorf("spent %d bytes, %d with a render in each round, and %d with 3", alone.Bytes, one.Bytes, three.Bytes)
	}
	if _, n, err := run(alone.Bytes, 3); n != 2 || err != nil {
		t.Errorf("%d violations in the bytes of one rule, %v", n, err)
	}
}

// A func that panics gives the Work back as it was.
func TestPanicGivesBackTheWork(t *testing.T) {
	decls := `"h":{"$type":"interface","f":{"$type":"func","params":{"n":"u32"},"result":"u32"}}`
	e := lazetest.Must(exportMain(t, decls, "{{ h.f(1u) }}", func(work *laze.Work, _ uint32, _ []laze.Arg, _ laze.View) error {
		lazetest.Must(work.Arena(100))
		panic("a bug")
	}))
	work := laze.Work{Memory: make([]byte, 1<<20)}
	for range 100 { // more than the arenas and the arguments that a Work holds
		func() {
			defer func() {
				if r := recover(); r != "a bug" {
					t.Fatal(r)
				}
			}()
			render(e, &work, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)})
		}()
	}
	if work.Limits != (laze.Limits{}) || len(work.Memory) != 1<<20 {
		t.Errorf("limits of %+v and %d bytes", work.Limits, len(work.Memory))
	}
}

// A func has at most 16 params, with its sink.
func TestMostParams(t *testing.T) {
	var params, args []string
	for i := range 15 {
		params, args = append(params, fmt.Sprintf(`"p%d":"u32",`, i)), append(args, fmt.Sprintf("%du", i))
	}
	decls := `"h":{"$type":"interface","f":{"$type":"func","params":{` + strings.Join(params, "") + `"out":{"$type":"sink","of":"u8"}}}}`
	e := lazetest.Must(exportMain(t, decls, "{{ h.f("+strings.Join(args, ", ")+") }}", func(_ *laze.Work, _ uint32, args []laze.Arg, _ laze.View) error {
		_, err := fmt.Fprint(&args[15].Sink, args[14].Bits)
		return err
	}))
	var out strings.Builder
	if err := render(e, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(&out)}); err != nil || out.String() != "14" {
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
		if err := iface.CheckArgs(&laze.Work{Memory: make([]byte, 1<<20)}, member, args); err != nil {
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
		if err := iface.CheckArgs(&laze.Work{Memory: make([]byte, 1<<20)}, member, args); err != nil {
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
