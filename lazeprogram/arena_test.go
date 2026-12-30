package lazeprogram_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazehtml"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// fill overwrites the free bytes of a.
func fill(a *laze.Arena) {
	b := (*arena.Arena)(a).Free()
	for n := copy(b, "\xff"); n < len(b); n *= 2 {
		copy(b[n:], b[:n])
	}
}

// op is a render or a check, which returns all that it gives.
type op struct {
	name string
	run  func(a *laze.Arena) (string, error)
}

// everyOp returns renders and a check that together use an arena in each way that there is. The code that they call
// fills all the memory that it is lent.
func everyOp(t *testing.T) []op {
	doc := `{"$schema":"laze:schema","$package":"example:set","$use":{"html":"laze:html"},
		"user":{"$type":"record","name":"string","tags":{"$type":"map","key":"string","value":"u32"},"by":{"$type":"option","of":"string"}},
		"entries":{"$type":"record","es":"kvs"},"kvs":{"$type":"list","of":"entry","$json":{"entries":true}},"entry":{"$type":"record","k":"string","v":"u32"},
		"tree":{"$type":"record","n":"u32","next":{"$type":"list","of":"tree"},"$rules":[{"id":"n","expression":"this.n < 3u"},{"id":"s","expression":"(string(this.n) + 'x').matches('^[0-9]x$')"}]},
		"h":{"$type":"interface","user":{"$type":"func","params":{"i":"u32"},"result":"user"},"text":{"$type":"func","params":{"s":"string"},"result":"string"},"same":{"$type":"func","params":{"s":"string"},"result":"string"},
			"count":{"$type":"func","params":{"us":{"$type":"list","of":"user"}},"result":"u32"},
			"part":{"$type":"func","params":{"out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"n":"u32","es":"entries","out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	host := func(iface laze.Interface) *fn {
		return &fn{iface, func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
			defer fill(a)
			fill(a)
			switch iface.MemberName(member) {
			case "user":
				name := strings.Repeat("aé<", int(args[0].Bits))
				user, _ := iface.MemberType(member)
				v, err := lazejson.Unmarshal(a, laze.Value{Type: user}, strings.NewReader(`{"name":"`+name+`","tags":{"b":2,"a":1},"by":"`+name+`"}`))
				return v.View.Arg().Bits, err
			case "text":
				return text(a, string(args[0].List().Bytes())+"!")
			case "same":
				return args[0].Bits, nil
			case "count":
				return uint64(args[0].List().Len()), nil
			}
			for range 3 {
				if _, err := args[0].Stream.(io.Writer).Write([]byte("<b>part</b>")); err != nil {
					return 0, err
				}
				fill(a)
			}
			return 0, nil
		}}
	}
	var entries []string
	for i := range 100 {
		entries = append(entries, fmt.Sprintf(`"k%03d":%d`, 100-i, i))
	}
	var ops []op
	for _, body := range []string{
		strings.Repeat("text ", 1800) + "{{ h.user(n).name }}{{ h.text('a') }}",
		"{% let u = h.user(n) %}{{ u.name }}{{ u.name }}{{ u.name }}{{ strings.quote(u.name) }}{{ u.by.value() }}",
		"{% let a = h.user(n) %}{% let b = h.user(n + 1u) %}{{ a.name }}{{ b.name + a.name }}{{ h.count([a, b, a]) }}{{ h.part() }}{{ h.text(b.name) }}",
		"{% for i in [1u, 2u, 3u, 4u, 5u] %}{{ h.user(i).name }}<a href=\"{{ h.text('javascript:x') }}\">{% let p = h.part() %}{{ p }}{{ p }}</a>{% end %}",
		"{% let s = h.user(n).name + '!' %}{{ h.same(s) }}{{ s }}",
		"{{ h.text('') }}<script type=\"application/json\">{{ es }}</script>",
		"{% let u = h.user(n) %}<script type=\"application/json\">{{ [u.name, u.name, u.name] }}</script><script type=\"application/json\">{{ u }}</script>",
	} {
		pkg, set := loadSetIn(t, lazeschema.HTML, nil, doc, "{% define main %}"+body+"{% end %}")
		iface, _ := pkg.Interface("h")
		e, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, host(iface))).Export("page")
		es, _ := pkg.Lookup("entries")
		x := lazetest.Must(lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: es}, strings.NewReader(`{"es":{`+strings.Join(entries, ",")+`}}`)))
		ops = append(ops, op{body, func(a *laze.Arena) (string, error) {
			// A report may come before the output that precedes its hole.
			var out, reported strings.Builder
			sink := writerFunc(func(b []byte) (int, error) { defer fill(a); return out.Write(b) })
			reports := laze.ValuesFunc(func(r lazehtml.Report) error {
				defer fill(a)
				reported.WriteString(r.String())
				return nil
			})
			err := render(e, a, laze.Arg{Bits: 700}, x.View.Arg(), laze.Arg{Stream: sink}, laze.Arg{Stream: reports})
			return out.String() + reported.String(), err
		}})
	}
	ty, _ := lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)).Lookup("tree")
	rules := lazetest.Must(lazeprogram.NewRules(ty))
	tree := `{"n":1,"next":[]}`
	for i := range 30 {
		tree = fmt.Sprintf(`{"n":%d,"next":[{"n":3,"next":[]},%s,{"n":12,"next":[]}]}`, i%4, tree)
	}
	v := decode(t, ty, tree)
	return append(ops, op{"a check", func(a *laze.Arena) (string, error) {
		var out strings.Builder
		for v, err := range rules.Check(a, v) {
			if err != nil {
				return out.String(), err
			}
			fmt.Fprintln(&out, v.Path(), v.Rule)
			fill(a)
		}
		return out.String(), nil
	}})
}

// An operation in an arena of any length gives what it gives with plenty, or fails with ErrTooLarge and leaves the
// arena as it was. Once it fits, it fits in 1 KiB more and any length past that.
func TestEveryMemory(t *testing.T) {
	block := make([]byte, 1<<22)
	for _, op := range everyOp(t) {
		want, err := op.run(laze.NewArena(block, 1<<24))
		if err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		fits := 0
		for size := 0; size < 100_000; size += 1 + size/64 {
			a := laze.NewArena(block[:size:size], 1<<24)
			mine, _ := a.NewString("mine")
			end := (*arena.Arena)(a).End()
			n := a.Len()
			got, err := op.run(a)
			switch {
			case err == nil && got != want:
				t.Fatalf("%s: other output in %d bytes", op.name, size)
			case err == nil && fits == 0:
				fits = size
			case err != nil && (err != laze.ErrTooLarge || fits > 0 && size > fits+1024):
				t.Fatalf("%s: %v in %d bytes, but it fits in %d", op.name, err, size, fits)
			}
			if a.Len() != n || (*arena.Arena)(a).End() != end || n > laze.Reserved && mine.String() != "mine" {
				t.Fatalf("%s: %v in %d bytes leaves values up to %d, not %d, and room up to %d, not %d", op.name, err, size, a.Len(), n, (*arena.Arena)(a).End(), end)
			}
		}
		if fits == 0 {
			t.Errorf("%s: it never fits", op.name)
		}
	}
}

// An operation with any number of steps less than it takes fails with ErrCostLimit, and leaves no value.
func TestEveryStep(t *testing.T) {
	block := make([]byte, 1<<18)
	for _, op := range everyOp(t) {
		a := laze.NewArena(block, 1<<24)
		want, err := op.run(a)
		if err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		took := 1<<24 - a.Steps()
		for n := uint64(0); n < took; n += 1 + took/100 {
			a := laze.NewArena(block, n)
			if _, err := op.run(a); !errors.Is(err, laze.ErrCostLimit) || a.Len() != laze.Reserved {
				t.Fatalf("%s with %d of %d steps: %v, and %d bytes of values", op.name, n, took, err, a.Len())
			}
		}
		a = laze.NewArena(block, took)
		if got, err := op.run(a); err != nil || got != want || a.Steps() != 0 {
			t.Errorf("%s with its %d steps: %v, and %d are left", op.name, took, err, a.Steps())
		}
	}
}

// Goroutines share a set, an instance and rules.
func TestGoroutines(t *testing.T) {
	for _, op := range everyOp(t) {
		want := lazetest.Must(op.run(laze.NewArena(make([]byte, 1<<18), 1<<24)))
		var all sync.WaitGroup
		for range 8 {
			all.Go(func() {
				a := laze.NewArena(make([]byte, 1<<18), 1<<30)
				for range 10 {
					if got, err := op.run(a); err != nil || got != want {
						t.Errorf("%s: other output, %v", op.name, err)
					}
				}
			})
		}
		all.Wait()
	}
}

// The bytes that a render writes in its arena grow with its output, and not with a power of it, however the output
// is held. The code that it calls counts them, as those that changed since it last ran. It overwrites the memory that
// it is lent, so that a copy to the same place counts too.
func TestLinearWork(t *testing.T) {
	doc := `{"$schema":"laze:schema","$package":"example:set","$use":{"html":"laze:html"},"item":{"$type":"record","s":"string"},"items":{"$type":"list","of":"item"},
		"h":{"$type":"interface","text":{"$type":"func","params":{"s":"string"},"result":"string"},"part":{"$type":"func","params":{"out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"page":{"$type":"interface","main":{"$type":"func","params":{"items":"items","out":{"$type":"sink","of":"html.html"},"reports":{"$type":"sink","of":"html.report"}}}},
		"web":{"$type":"world","imports":["h"],"exports":["page"]}}`
	const size = 1 << 16
	for _, hole := range []string{
		`{{ h.text(i.s) }}`,
		`{{ h.part() }}`,
		`{% let p = h.part() %}{{ p }}{{ h.text("") }}`,
		`<a href="{{ i.s }}">x</a>{{ h.text("") }}`,
		`<script type="application/json">{{ i }}</script>{{ h.text("") }}`,
	} {
		for _, use := range []string{`{{ body(items) }}`, `{% let b = body(items) %}{{ b }}`} {
			_, set := loadSetIn(t, lazeschema.HTML, nil, doc, `{% define body(items: items) %}{% for i in items %}<p title="{{ i.s }}">`+hole+`</p>{% end %}{% end %}{% define main %}`+use+`{% end %}`)
			block, last := make([]byte, size), make([]byte, size)
			changed := 0
			var a *laze.Arena
			count := func() {
				for i, b := range block {
					if b != last[i] {
						changed++
					}
				}
				fill(a)
				copy(last, block)
			}
			h := set.Imports()[0]
			e, _ := lazetest.Must(lazeprogram.Instantiate(context.Background(), lazetest.Arena(), set, &fn{h, func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
				count()
				if h.MemberName(member) == "text" {
					return text(a, string(args[0].List().Bytes()))
				}
				_, err := io.WriteString(args[0].Stream.(io.Writer), "<b>part</b>")
				return 0, err
			}})).Export("page")
			work := func(n int) int {
				var items strings.Builder
				for i := range n {
					fmt.Fprintf(&items, `,{"s":"javascript:%d"}`, i*i)
				}
				v := decode(t, e.Interface().ParamType(0, 0), "["+items.String()[1:]+"]")
				a = laze.NewArena(block, 1<<24)
				count()
				changed = 0
				err := render(e, a, v.View.List(0).Arg(),
					laze.Arg{Stream: writerFunc(func(b []byte) (int, error) { count(); return len(b), nil })},
					laze.Arg{Stream: laze.ValuesFunc(func(laze.View) error { count(); return nil })})
				if err != nil {
					t.Fatal(err)
				}
				return changed
			}
			if one, four := work(50), work(200); four > 5*one {
				t.Errorf("%s in %s: %d bytes for 50 items, and %d for 200", hole, use, one, four)
			}
		}
	}
}

// Operations nest in the code that they call up to the limit, in any order. Past it, or when the innermost code fails
// or panics, each gives back all that it took.
func TestNestedOperations(t *testing.T) {
	x := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","s":{"$type":"record","s":"string","$rules":[{"id":"r","expression":"this.s == 'x'"}]}}`, lazetest.NoDocuments))
	ty, _ := x.Lookup("s")
	rules := lazetest.Must(lazeprogram.NewRules(ty))
	value := decode(t, ty, `{"s":"abc"}`)
	var inner []func() error // what the host code of each render that is open runs
	renders := func(body string) func(a *laze.Arena, in func() error) error {
		e := lazetest.Must(exportMain(t, `"h":{"$type":"interface","f":{"$type":"func","result":"string"},"part":{"$type":"func","params":{"out":{"$type":"sink","of":"u8"}}}}`, body, func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
			if err := inner[len(inner)-1](); err != nil {
				return 0, err
			}
			if member == 1 {
				_, err := io.WriteString(args[0].Stream.(io.Writer), "part")
				return 0, err
			}
			return text(a, "result")
		}))
		return func(a *laze.Arena, in func() error) error {
			inner = append(inner, in)
			defer func() { inner = inner[:len(inner)-1] }()
			return render(e, a, laze.Arg{Stream: io.Discard})
		}
	}
	hello := nested(t, "", "hello")
	// deep is how many calls each is.
	ops := []struct {
		deep int
		run  func(a *laze.Arena, in func() error) error
	}{
		{2, renders("a{{ h.f() }}")},
		{2, renders("a{{ size(h.part()) }}")},
		{2, renders("a{{ h.part() }}")},
		{2, func(a *laze.Arena, in func() error) error {
			return render(hello, a, laze.Arg{Stream: writerFunc(func(b []byte) (int, error) { return len(b), in() })})
		}},
		{1, func(a *laze.Arena, in func() error) error {
			return lazejson.Marshal(writerFunc(func(b []byte) (int, error) { return len(b), in() }), a, value)
		}},
		{1, func(a *laze.Arena, in func() error) error {
			for _, err := range rules.Check(a, value) {
				if err == nil {
					err = in()
				}
				if err != nil {
					return err
				}
			}
			return nil
		}},
	}
	random := rand.New(rand.NewPCG(1, 2))
	failure := errors.New("the innermost code failed")
	for range 1000 {
		var chain []int
		deep := 0
		for limit := 1 + random.IntN(40); deep < limit; deep += ops[chain[len(chain)-1]].deep {
			chain = append(chain, random.IntN(len(ops)))
		}
		end := []func() error{
			func() error { return nil },
			func() error { return failure },
			func() error { panic(failure) },
		}[random.IntN(3)]
		a := lazetest.Arena()
		mine := lazetest.Must(a.NewString("mine"))
		n := a.Len()
		for _, i := range chain {
			next := end
			end = func() error {
				if _, err := a.NewString("more"); err != nil {
					return err
				}
				return ops[i].run(a, next)
			}
		}
		var err error
		if r := lazetest.Caught(func() { err = end() }); r != nil {
			err = r
		}
		// The innermost code may write, which is one call more.
		if tooDeep := errors.Is(err, laze.ErrTooLarge); deep > 32 && !tooDeep || deep < 31 && tooDeep || !tooDeep && err != nil && !errors.Is(err, failure) {
			t.Fatalf("%v, %d calls deep: %v", chain, deep, err)
		}
		a.Truncate(n)
		if free := len((*arena.Arena)(a).Free()); free != 1<<20-int(n) || mine.String() != "mine" {
			t.Fatalf("%v, %d calls deep: %d bytes are free after it, and mine is %q", chain, deep, free, mine)
		}
	}
}
