package laze_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// op is an operation of laze/conformance/interfaces/calls.json, which its README.md describes.
type op struct {
	Add, Write, Log, Echo                               *string
	Times, Depth                                        int
	Most                                                uint32
	Call, Text, Violations, Encode, Decode, Instantiate []op
	Sink, Logs, Source, Puts, Reports, Part, After      []op
	Fail, Reset, Check, Read, Stage                     bool
	Truncate                                            *uint32
	Put, Copy, Take, Give, CheckNames                   *given
	Render, Output, Error                               string
	Kept                                                *string
}

// given is a value of the type names, at root of an arena.
type given struct {
	Arena string
	Root  uint32
}

// streams are what the operations of a list write to and read from.
type streams struct {
	to, log io.Writer
	from    io.Reader
	names   laze.Values
}

// calls runs the operations of a case of calls.json.
type calls struct {
	t          *testing.T
	served     *laze.Arena // where the lists run that serve a stream
	host       laze.Interface
	one, names laze.Type
	rules      *lazeprogram.Rules
	set        *lazeprogram.Set
	kept       map[laze.String]string // the strings that have to read the same at the end
	part       body                   // the members of part, for the render that runs
}

// run runs ops in a, whose streams are s. It returns the error of the first that fails and is not expected to.
func (c *calls) run(a *laze.Arena, s streams, ops []op) error {
	for _, o := range ops {
		err := c.do(a, s, o)
		if o.Error == "" && err != nil {
			return err
		}
		if o.Error != "" && !is(err, o.Error) {
			c.t.Errorf("%v, want %s", err, o.Error)
		}
	}
	return nil
}

// is reports whether err is the error want of an operation: its code, or for a value that is not valid the end of its
// message.
func is(err error, want string) bool {
	if strings.Contains(want, " at offset ") {
		return err != nil && strings.HasSuffix(err.Error(), want)
	}
	return err != nil && code(err) == want
}

// code returns the code of err. An error of the code that a call runs is a call_failed.
func code(err error) string {
	if e, ok := errors.AsType[*laze.CallError](err); ok {
		return e.Code
	}
	for _, e := range []error{laze.ErrTooLarge, laze.ErrCostLimit} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return "call_failed"
}

var errFail = errors.New("fails")

func (c *calls) do(a *laze.Arena, s streams, o op) error {
	ctx := c.t.Context()
	call := func(member string, args []laze.Arg, run body) error {
		i, _ := c.host.Member(member)
		_, err := laze.Call(ctx, a, impl{c.host, run}, i, args[:c.host.Params(i)])
		return err
	}
	// serve returns a stream that runs ops for each use, or if there are none, the one of s.
	serve := func(ops []op, of any) any {
		if ops == nil {
			return of
		}
		return stream(func() error { return c.run(c.served, s, ops) })
	}
	switch {
	case o.Add != nil:
		x, err := a.NewString(*o.Add)
		if err == nil && o.Kept != nil {
			c.kept[x] = *o.Kept
		}
		return err
	case o.Text != nil:
		had := s
		_, err := a.NewText(cmp.Or(o.Most, 64), func(w io.Writer) error {
			had.to = w
			return c.run(a, had, o.Text)
		})
		if err != nil {
			return err
		}
		return c.run(a, had, o.After)
	case o.Write != nil:
		_, err := io.WriteString(s.to, strings.Repeat(*o.Write, max(o.Times, 1)))
		return refused(err)
	case o.Log != nil:
		_, err := io.WriteString(s.log, *o.Log)
		return refused(err)
	case o.Read:
		_, err := s.from.Read(make([]byte, 1))
		return refused(err)
	case o.Put != nil:
		return refused(s.names.Put(c.value(o.Put).Arg))
	case o.Call != nil:
		had, depth := s, max(o.Depth, 1)
		var run body
		run = func(a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
			if depth--; depth > 0 {
				return 0, call("run", args, run)
			}
			had = streams{args[0].Stream.(io.Writer), args[1].Stream.(io.Writer), args[2].Stream.(io.Reader), args[3].Stream.(laze.Values)}
			return 0, c.run(a, had, o.Call)
		}
		err := call("run", []laze.Arg{{Stream: serve(o.Sink, s.to)}, {Stream: serve(o.Logs, s.log)},
			{Stream: serve(o.Source, s.from)}, {Stream: serve(o.Puts, s.names)}}, run)
		if err != nil {
			return err
		}
		return c.run(a, had, o.After)
	case o.Fail:
		return errFail
	case o.Reset:
		a.Reset()
	case o.Truncate != nil:
		a.Truncate(*o.Truncate)
	case o.Check, o.Violations != nil:
		v := []byte{8: 1}
		if !o.Check {
			v[8] = 0
		}
		for _, err := range c.rules.Check(a, c.one.At(laze.View{Arena: laze.OpenArena(v), Offset: laze.Reserved})) {
			if err == nil {
				err = c.run(c.served, s, o.Violations)
			}
			if err != nil {
				return err
			}
		}
	case o.CheckNames != nil:
		for _, err := range lazetest.Must(lazeprogram.Load(c.names.Linked)).Rules(c.names).Check(a, c.value(o.CheckNames)) {
			return err
		}
	case o.Encode != nil:
		var e lazejson.Encoder
		e.Reset(a, c.one.At(laze.View{Arena: laze.OpenArena([]byte{8: 1}), Offset: laze.Reserved}))
		for piece := make([]byte, 128); ; {
			_, err := e.Read(piece)
			if err == io.EOF {
				return nil
			}
			if err == nil {
				err = c.run(a, s, o.Encode)
			}
			if err != nil {
				return err
			}
		}
	case o.Decode != nil:
		var d lazejson.Decoder
		d.Reset(a, c.one)
		err := c.run(a, s, o.Decode)
		if err == nil {
			_, err = d.Write([]byte("1"))
		}
		if _, end := d.Value(); err == nil {
			err = end
		}
		return err
	case o.Copy != nil:
		_, err := c.names.Copy(a, c.value(o.Copy).Arg)
		return err
	case o.Take != nil:
		return call("take", []laze.Arg{c.value(o.Take).Arg}, func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
			_, err := a.NewString("ran")
			return 0, err
		})
	case o.Give != nil:
		return call("give", nil, func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
			_, err := a.NewBytes(lazetest.Unhex(c.t, o.Give.Arena)[laze.Reserved:])
			return uint64(o.Give.Root), err
		})
	case o.Echo != nil:
		s, err := a.NewString(*o.Echo)
		if err != nil {
			return err
		}
		return call("echo", []laze.Arg{s.Arg()}, func(_ *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) { return args[0].Bits, nil })
	case o.Stage:
		return call("give", nil, func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) {
			b := a.Build(16, 4)
			v, err := b.Append()
			return v.Arg().Bits, err
		})
	case o.Instantiate != nil:
		_, err := c.instantiate(a, func(a *laze.Arena) error { return c.run(a, s, o.Instantiate) })
		return err
	case o.Render != "":
		return c.render(a, s, o, serve)
	}
	return nil
}

// value returns the value that v is.
func (c *calls) value(v *given) laze.Value {
	return c.names.At(laze.View{Arena: laze.OpenArena(lazetest.Unhex(c.t, v.Arena)), Offset: v.Root})
}

// refused returns the error of a use of a stream, which gives that of the stream as it is.
func refused(err error) error {
	if errors.Is(err, errFail) {
		return &laze.CallError{Code: "refused", Err: err}
	}
	return err
}

// instantiate returns an instance of the set, whose value site.n runs n.
func (c *calls) instantiate(a *laze.Arena, n func(a *laze.Arena) error) (*lazeprogram.Instance, error) {
	var impls []laze.Implementation
	for _, x := range c.set.Imports() {
		if x.Name() == "site" {
			impls = append(impls, impl{x, func(a *laze.Arena, _ uint32, _ []laze.Arg) (uint64, error) { return 1, n(a) }})
		} else {
			impls = append(impls, impl{x, func(a *laze.Arena, i uint32, args []laze.Arg) (uint64, error) { return c.part(a, i, args) }})
		}
	}
	return lazeprogram.Instantiate(c.t.Context(), a, c.set, impls...)
}

// render renders the func that o names.
func (c *calls) render(a *laze.Arena, s streams, o op, serve func([]op, any) any) error {
	in := lazetest.Must(c.instantiate(lazetest.Arena(), func(*laze.Arena) error { return nil }))
	page, _ := in.Export("page")
	c.part = func(a *laze.Arena, i uint32, args []laze.Arg) (uint64, error) {
		if len(args) == 0 {
			t, err := a.NewString("t")
			return t.Arg().Bits, err
		}
		s := s
		s.to = args[0].Stream.(io.Writer)
		return 0, c.run(a, s, o.Part)
	}
	var out strings.Builder
	sink := serve(o.Sink, io.Discard).(io.Writer)
	member, _ := page.Interface().Member(o.Render)
	_, err := laze.Call(c.t.Context(), a, page, member, []laze.Arg{{Stream: io.MultiWriter(&out, sink)}, {Stream: serve(o.Reports, nil)}})
	if err == nil && out.String() != o.Output {
		c.t.Errorf("rendered %q, want %q", &out, o.Output)
	}
	return err
}

// body is the code of the members of an interface, and impl is the interface with it.
type body func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error)

type impl struct {
	x   laze.Interface
	run body
}

func (i impl) Interface() laze.Interface { return i.x }

func (i impl) Run(_ context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	return i.run(a, member, args)
}

// stream is a sink or a source that calls itself for each use. A read gives one byte.
type stream func() error

func (s stream) Write(b []byte) (int, error) { return len(b), s() }
func (s stream) Read([]byte) (int, error)    { return 1, s() }
func (s stream) Put(laze.Arg) error          { return s() }

type reader func(b []byte) (int, error)

func (r reader) Read(b []byte) (int, error) { return r(b) }

// TestCallsSuite runs laze/conformance/interfaces/calls.json.
func TestCallsSuite(t *testing.T) {
	var suite struct {
		Schema string
		Set    *struct {
			Package json.RawMessage
			Sources map[string]string
		}
		Cases []struct {
			Name        string
			Steps, Left *uint64
			Size        *uint32
			Run         []op
			Values      *string
			Served      *string
		}
	}
	lazetest.ReadSuite(t, "interfaces/calls.json", &suite)
	l := lazetest.Must(lazetest.Build(suite.Schema, lazetest.NoDocuments))
	host, _ := l.Interface("host")
	one, _ := l.Lookup("one")
	names, _ := l.Lookup("names")
	rules := lazetest.Must(lazeprogram.Load(one.Linked)).Rules(one)
	var set *lazeprogram.Set
	if suite.Set != nil {
		var sources []lazeschema.Source
		for label, text := range suite.Set.Sources {
			sources = append(sources, lazeschema.Source{Label: label, Text: text})
		}
		pages := lazetest.Must(lazetest.Build(string(suite.Set.Package), lazetest.NoDocuments))
		file, _, err := lazeschema.CompileSet(lazeschema.HTML, pages, sources)
		if err != nil {
			t.Fatal(err)
		}
		set = lazetest.Must(lazetest.Must(lazeprogram.Load(pages)).LoadSet(file))
	}
	for _, c := range suite.Cases {
		t.Run(c.Name, func(t *testing.T) {
			steps, size := uint64(1<<20), uint32(1<<16)
			if c.Steps != nil {
				steps = *c.Steps
			}
			if c.Size != nil {
				size = *c.Size
			}
			a, served := laze.NewArena(make([]byte, size), steps), laze.NewArena(make([]byte, size), steps)
			r := &calls{t: t, served: served, host: host, one: one, names: names, rules: rules, set: set, kept: map[laze.String]string{}}
			outer := streams{io.Discard, io.Discard, strings.NewReader(""), laze.ValuesFunc(func(laze.Arg) error { return nil })}
			if err := r.run(a, outer, c.Run); err != nil {
				t.Fatal(err)
			}
			if got := string(a.Bytes()[laze.Reserved:]); c.Values != nil && got != *c.Values {
				t.Errorf("values %q, want %q", got, *c.Values)
			}
			if got := string(served.Bytes()[laze.Reserved:]); c.Served != nil && got != *c.Served {
				t.Errorf("served %q, want %q", got, *c.Served)
			}
			for s, want := range r.kept {
				if s.String() != want {
					t.Errorf("a string reads %q, want %q", s, want)
				}
			}
			if c.Left != nil && a.Steps() != *c.Left {
				t.Errorf("%d steps left, want %d", a.Steps(), *c.Left)
			}
		})
	}
}

// An empty list or map is a valid argument, also the zero one, which has no arena. A func without a result gives 0,
// whatever its code returns.
func TestEmptyListArgument(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","l":{"$type":"list","of":"string"},"m":{"$type":"map","key":"string","value":"u32"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"l":"l","m":"m"}}}}`, lazetest.NoDocuments)).Interface("i")
	a := lazetest.Arena()
	f := impl{x, func(*laze.Arena, uint32, []laze.Arg) (uint64, error) { return 7, nil }}
	for _, arg := range []laze.Arg{{}, lazetest.Must(a.NewList(0, 8, 4)).Arg()} {
		if bits, err := laze.Call(context.Background(), a, f, 0, []laze.Arg{arg, arg}); bits != 0 || err != nil {
			t.Errorf("%d, %v", bits, err)
		}
	}
}

// Type.Result copies an argument, whose place is no result, and the call checks the bits that its code returns, whatever
// Type.Result gave the code before. An element that a builder staged is no argument yet.
func TestTypeResult(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","r":{"$type":"record","s":"string"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"x":"r"},"result":"r"}}}`, lazetest.NoDocuments)).Interface("i")
	r, _ := x.MemberType(0)
	a, other := lazetest.Arena(), lazetest.Arena()
	name := func(v laze.View, s string) laze.Arg {
		v.PutStr(0, lazetest.Must(v.Arena.NewString(s)))
		return v.Arg()
	}
	call := func(arg laze.Arg, past uint64) (string, error) {
		bits, err := laze.Call(t.Context(), a, impl{x, func(a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
			bits, err := r.Result(a, args[0])
			return bits + past, err
		}}, 0, []laze.Arg{arg})
		if err != nil {
			if bits != 0 {
				t.Errorf("a call that failed gives the bits %d", bits)
			}
			return "", err
		}
		return laze.View{Arena: a, Offset: uint32(bits)}.Str(0).String(), nil
	}
	ada := name(lazetest.Must(r.New(other)), "Ada")
	for want, arg := range map[string]laze.Arg{"Ada": ada, "Bob": name(lazetest.Must(r.New(a)), "Bob")} {
		if got, err := call(arg, 0); err != nil || got != want {
			t.Errorf("%q, %v, want %s", got, err, want)
		}
	}
	b := a.Build(8, 4)
	_, staged := call(name(lazetest.Must(b.Append()), "Cy"), 0)
	_, past := call(ada, 1000)
	for err, want := range map[error]string{staged: "i.f's argument x: out_of_bounds", past: "the result is not valid: out_of_bounds"} {
		if err == nil || !strings.HasPrefix(err.Error(), "call_failed: "+want) {
			t.Errorf("%v, want %s", err, want)
		}
	}
}

// Code that an operation gives bytes or a value to has no use of the operation's arena. If it has the arena all the
// same, it finds no room there, makes no calls, and drops nothing. It can read the values.
func TestShutArena(t *testing.T) {
	l := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","one":{"$type":"u8","$rules":[{"id":"one","expression":"this > 0u"}]},"r":{"$type":"record","n":"u8"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"u8"},"values":{"$type":"sink","of":"r"},"from":{"$type":"source","of":"u8"}}},"g":{"$type":"func"}}}`,
		lazetest.NoDocuments))
	x, _ := l.Interface("i")
	one, _ := l.Lookup("one")
	rules := lazetest.Must(lazeprogram.Load(one.Linked)).Rules(one)
	f, _ := x.Member("f")
	g, _ := x.Member("g")
	a := lazetest.Arena()
	name := lazetest.Must(a.NewString("Ada"))
	uses := 0
	use := stream(func() error {
		uses++
		_, full := a.NewString("x")
		_, call := laze.Call(t.Context(), a, impl{x, func(*laze.Arena, uint32, []laze.Arg) (uint64, error) { return 0, nil }}, g, nil)
		steps := a.Steps()
		a.Reset()
		a.Truncate(laze.Reserved)
		if full != laze.ErrTooLarge || call != laze.ErrTooLarge || a.Steps() != steps || name.String() != "Ada" {
			t.Errorf("an add: %v, a call: %v, %d steps of %d, and a value reads %q", full, call, a.Steps(), steps, name)
		}
		return nil
	})
	r := laze.Arg{Arena: laze.OpenArena([]byte{8: 1}), Bits: laze.Reserved}
	code := func(a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
		had := a.Len()
		_, err := io.WriteString(args[0].Stream.(io.Writer), "x")
		_, read := args[2].Stream.(io.Reader).Read(make([]byte, 1))
		err = errors.Join(err, read, args[1].Stream.(laze.Values).Put(r), lazejson.Marshal(use, a, one.At(lazetest.Must(a.New(1, 1)))))
		_, decode := lazejson.Decode(a, one, io.MultiReader(use, strings.NewReader("")))
		for _, check := range rules.Check(a, laze.Value{Type: one}) {
			err = errors.Join(err, check, use())
		}
		if a.Len() == had || decode == nil {
			t.Errorf("the values end at %d after %d, and a decode of a zero byte gives %v", a.Len(), had, decode)
		}
		return 0, err
	}
	if _, err := laze.Call(t.Context(), a, impl{x, code}, f, []laze.Arg{{Stream: use}, {Stream: use}, {Stream: use}}); err != nil || uses != 6 {
		t.Errorf("%v after %d uses, want 6", err, uses)
	}
	if _, err := a.NewString("y"); err != nil {
		t.Error(err)
	}
}

// A func reads a byte or more from a source that sometimes gives none, and one that never gives any refuses.
func TestSourceWithoutBytes(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case",
		"i":{"$type":"interface","f":{"$type":"func","params":{"from":{"$type":"source","of":"u8"}}}}}`, lazetest.NoDocuments)).Interface("i")
	for after, want := range map[int]error{3: nil, math.MaxInt: io.ErrNoProgress} {
		from := reader(func([]byte) (int, error) {
			if after--; after < 0 {
				return 1, nil
			}
			return 0, nil
		})
		n := 0
		_, err := laze.Call(t.Context(), lazetest.Arena(), impl{x, func(_ *laze.Arena, _ uint32, args []laze.Arg) (_ uint64, err error) {
			n, err = args[0].Stream.(io.Reader).Read(make([]byte, 1))
			return 0, err
		}}, 0, []laze.Arg{{Stream: from}})
		if !errors.Is(err, want) || n != 1 && want == nil {
			t.Errorf("%d bytes and %v, want %v", n, err, want)
		}
	}
}
