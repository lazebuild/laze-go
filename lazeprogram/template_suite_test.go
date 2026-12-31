package lazeprogram_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazehtml"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

const conformance = "../.laze/conformance"

// templateCase is a case of laze/conformance/template, which its README.md describes.
type templateCase struct {
	Name, Set, Func string
	Args            []json.RawMessage
	Answers         map[string]json.RawMessage
	Links           map[string]string
	Limits          struct{ Steps *uint64 }
	Filtered        []string
	Output          *string
	Error           *string
	Steps           *uint64
}

// templateSet is a set of a suite file: its package's document, and its sources by label.
type templateSet struct {
	Mode    string
	Package json.RawMessage
	Sources map[string]string
}

// rendered is what a case gives, as the suite writes it: its output and filtered values, or its
// error, and the steps the render took if it reached the machine.
type rendered struct {
	Output   string
	Filtered []string
	Error    string
	Steps    *uint64
}

// schemaDocs returns the schema documents in dir, by package name.
func schemaDocs(t *testing.T, dir string) map[string][]byte {
	docs := map[string][]byte{}
	for _, p := range lazetest.Must(filepath.Glob(filepath.Join(dir, "*.json"))) {
		text := lazetest.Must(os.ReadFile(p))
		docs[packageOf(t, text)] = text
	}
	return docs
}

func packageOf(t *testing.T, doc []byte) string {
	var head struct {
		Package string `json:"$package"`
	}
	if err := json.Unmarshal(doc, &head); err != nil {
		t.Fatal(err)
	}
	return head.Package
}

// TestTemplateSuite runs laze/conformance/template. Each set compiles with
// lazeschema.CompileSet, LoadSet loads it, Instantiate links it to a host that gives the case's
// answers or to the export of another set, and its export renders. The output, filtered values, error and
// steps must be the case's.
func TestTemplateSuite(t *testing.T) {
	dir := filepath.Join(conformance, "template")
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err == nil && len(paths) == 0 {
		err = errors.New("no template suite in " + dir)
	}
	if err != nil {
		t.Fatal(err)
	}
	docs := schemaDocs(t, filepath.Join(dir, "schemas"))
	var errs []string
	n := 0
	for _, p := range paths {
		if filepath.Base(p) == "escape-corpus.json" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var suite struct {
			Sets  map[string]templateSet
			Cases []templateCase
		}
		if err := json.Unmarshal(data, &suite); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		sets := map[string]*compiled{}
		compile := func(name string) *compiled {
			if sets[name] == nil {
				s := suite.Sets[name]
				sets[name] = compileSet(t, docs, &s)
			}
			return sets[name]
		}
		for _, c := range suite.Cases {
			n++
			name := filepath.Base(p) + ": " + c.Name
			got, want := run(t, compile, &c), c.want()
			if !reflect.DeepEqual(got, want) {
				errs = append(errs, fmt.Sprintf("%s: got %s, want %s", name, show(got), show(want)))
			}
		}
	}
	t.Logf("%d cases", n)
	if len(errs) > 0 {
		t.Errorf("%d of %d cases fail:\n%s", len(errs), n, strings.Join(errs, "\n"))
	}
}

// TestCompiledTemplateSuite runs laze/conformance/program/template.json, the cases of TestTemplateSuite with
// sets that the reference compiled.
func TestCompiledTemplateSuite(t *testing.T) {
	var suite struct {
		Bundles []lazetest.Bundle
		Sets    []struct {
			Name, Program string
			Bundles       []int
		}
		Cases []templateCase
	}
	lazetest.ReadSuite(t, "program/template.json", &suite)
	ls := lazetest.LinkBundles(t, suite.Bundles)
	sets := map[string]*compiled{}
	for _, s := range suite.Sets {
		var packages []*laze.Linked
		for _, i := range s.Bundles {
			packages = append(packages, ls[i])
		}
		sets[s.Name] = &compiled{set: lazetest.Must(lazeprogram.LoadSet(lazetest.Unhex(t, s.Program), packages...))}
	}
	for i, c := range suite.Cases {
		got, want := run(t, func(name string) *compiled { return sets[name] }, &c), c.want()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("case %d, %s: got %s, want %s", i, c.Set, show(got), show(want))
		}
	}
}

// TestEscapeCorpus runs laze/conformance/template/escape-corpus.json, which the README.md there describes.
func TestEscapeCorpus(t *testing.T) {
	var suite struct {
		Sets   map[string]templateSet
		Groups []struct {
			Set, Constructor string
			Inputs           [][]json.RawMessage
		}
	}
	lazetest.ReadSuite(t, "template/escape-corpus.json", &suite)
	docs := schemaDocs(t, filepath.Join(conformance, "template/schemas"))
	a := lazetest.Arena()
	for _, g := range suite.Groups {
		s := suite.Sets[g.Set]
		in := lazetest.Must(lazeprogram.Instantiate(t.Context(), lazetest.Arena(), compileSet(t, docs, &s).set))
		page, _ := in.Export("page")
		for _, input := range g.Inputs {
			a.Reset()
			v, filtered := input[0], false
			if g.Constructor != "" {
				v = fmt.Appendf(nil, `{%q: %s}`, g.Constructor, v)
			}
			var out strings.Builder
			_, err := laze.Call(t.Context(), a, page, 0, []laze.Arg{
				lazetest.Must(decodeArg(a, page.Interface().ParamType(0, 0), v)),
				{Stream: &out},
				{Stream: laze.ValuesFunc(func(laze.Arg) error { filtered = true; return nil })},
			}[:page.Interface().Params(0)])
			var want string
			lazetest.Check(json.Unmarshal(input[1], &want))
			if err != nil || out.String() != want || filtered != (len(input) > 2) {
				t.Errorf("%s of %s: %q, %t, %v, want %q", g.Set, input[0], &out, filtered, err, want)
			}
		}
	}
}

// want returns what the render of c gives.
func (c *templateCase) want() rendered {
	r := rendered{Filtered: c.Filtered, Steps: c.Steps}
	if c.Output != nil {
		r.Output = *c.Output
	}
	if c.Error != nil {
		r.Error = *c.Error
	}
	return r
}

func show(r rendered) string {
	s := fmt.Sprintf("{output %q filtered %q error %q", r.Output, r.Filtered, r.Error)
	if r.Steps != nil {
		s += fmt.Sprintf(" %d steps", *r.Steps)
	}
	return s + "}"
}

// compiled is a set compiled and loaded, or why it did not compile.
type compiled struct {
	set *lazeprogram.Set
	err error
}

// compileSet compiles s, whose package uses the schema documents docs, and loads it.
func compileSet(t *testing.T, docs map[string][]byte, s *templateSet) *compiled {
	var sources []lazeschema.Source
	for _, label := range slices.Sorted(maps.Keys(s.Sources)) {
		sources = append(sources, lazeschema.Source{Label: label, Text: s.Sources[label]})
	}
	l, err := lazetest.Build(string(s.Package), func(name string) ([]byte, error) {
		if d, ok := docs[name]; ok {
			return d, nil
		}
		return nil, errors.New("no document of " + name)
	})
	if err != nil {
		return &compiled{err: err}
	}
	mode, ok := map[string]lazeschema.Mode{"text": lazeschema.Text, "html": lazeschema.HTML}[s.Mode]
	if !ok {
		t.Fatalf("no mode %q", s.Mode)
	}
	file, _, err := lazeschema.CompileSet(mode, l, sources)
	var se *lazeschema.SetError
	if errors.As(err, &se) {
		// A case records the first error.
		return &compiled{err: errors.New(se.Diagnostics[0].String())}
	}
	if err != nil {
		return &compiled{err: err}
	}
	set, err := lazeprogram.LoadSet(file, l)
	if err != nil {
		t.Fatalf("a set that compiled: %v", err)
	}
	return &compiled{set: set}
}

// run runs case c, whose sets compile gives by name.
func run(t *testing.T, compile func(name string) *compiled, c *templateCase) rendered {
	failed := func(err error) rendered { return rendered{Error: err.Error()} }
	ctx := context.Background()
	// export links the set name to impls, and returns its export of iface.
	export := func(name, iface string, impls ...laze.Implementation) (*lazeprogram.Export, error) {
		s := compile(name)
		if s.err != nil {
			return nil, s.err
		}
		for _, i := range s.set.Imports() {
			if !slices.ContainsFunc(impls, func(x laze.Implementation) bool { return x.Interface().Name() == i.Name() }) {
				impls = append(impls, &host{i, c.Answers})
			}
		}
		in, err := lazeprogram.Instantiate(ctx, lazetest.Arena(), s.set, impls...)
		if err != nil {
			return nil, err
		}
		x, ok := in.Export(iface)
		if !ok {
			t.Fatalf("no export %s", iface)
		}
		return x, nil
	}
	var impls []laze.Implementation
	for iface, name := range c.Links {
		x, err := export(name, iface)
		if err != nil {
			t.Fatal(err)
		}
		impls = append(impls, x)
	}
	iface, fn, _ := strings.Cut(c.Func, ".")
	x, err := export(c.Set, iface, impls...)
	if err != nil {
		return failed(err)
	}
	i := x.Interface()
	member, ok := i.Member(fn)
	if !ok {
		return failed(errors.New(iface + " has no func " + fn))
	}
	args, err := decodeArgs(i, member, c.Args)
	if err != nil {
		return failed(err)
	}
	limit := uint64(1 << 24)
	if c.Limits.Steps != nil {
		limit = *c.Limits.Steps
	}
	a := laze.NewArena(make([]byte, 1<<20), limit)
	var got rendered
	var out bytes.Buffer
	args = append(args, laze.Arg{Stream: &out})
	if i.ParamType(member, i.Params(member)-1).Pass() == laze.PassValues {
		args = append(args, laze.Arg{Stream: laze.ValuesFunc(func(r lazehtml.Report) error {
			got.Filtered = append(got.Filtered, r.String())
			return nil
		})})
	}
	_, err = laze.Call(ctx, a, x, member, args)
	switch {
	case errors.Is(err, laze.ErrTooLarge):
		t.Fatal("the arena is too small")
	case err != nil:
		got = rendered{Error: err.Error()}
	default:
		got.Output = out.String()
	}
	steps := limit - a.Steps()
	got.Steps = &steps
	return got
}

// nodeOf returns the layout node of the data node of t.
func nodeOf(t laze.Type) layout.Node { return meta.NodeOf(t.Deref()) }

// decodeArgs returns the arguments of member of i that the JSON values args give.
func decodeArgs(i laze.Interface, member uint32, args []json.RawMessage) (out []laze.Arg, err error) {
	for j, v := range args {
		x, err := decodeArg(lazetest.Arena(), i.ParamType(member, uint32(j)), v)
		if err != nil {
			return nil, fmt.Errorf("argument %d: %w", j+1, err)
		}
		out = append(out, x)
	}
	return out, nil
}

// decodeArg returns the value of type t that the JSON v gives, in a.
func decodeArg(a *laze.Arena, t laze.Type, v json.RawMessage) (laze.Arg, error) {
	if nodeOf(t).Kind() == layout.NodeKindTrusted {
		x, err := a.NewString(construct(t, v))
		return x.Arg(), err
	}
	x, err := lazejson.Decode(a, t, bytes.NewReader(v))
	var je *lazejson.Error
	if errors.As(err, &je) {
		return laze.Arg{}, fmt.Errorf("%s at %s", je.Code, strconv.Quote(lazejson.Pointer(v, int(je.Offset))))
	}
	return x.Arg, err
}

// construct returns the text of trusted type t that the constructor v makes: {"known": s} of any,
// {"escape": s} of html or {"sanitize": s} of url.
func construct(t laze.Type, v json.RawMessage) string {
	var m map[string]string
	if err := json.Unmarshal(v, &m); err != nil || len(m) != 1 {
		panic(fmt.Sprintf("a constructor: %s", v))
	}
	a := lazetest.Arena()
	// The laze:html of a compiled set is linked apart from that of lazehtml.
	is := func(x laze.Type) bool {
		return t.Deref().Linked.Hash == x.Linked.Hash && t.Deref().Index == x.Index
	}
	for c, s := range m {
		switch {
		case c == "known":
			return s
		case c == "escape" && is(lazehtml.TypeHtml):
			h, err := lazehtml.EscapeHtml(a, s)
			if err != nil {
				panic(err)
			}
			return h.Str().String()
		case c == "sanitize" && is(lazehtml.TypeUrl):
			u, err := lazehtml.SanitizeUrl(a, s)
			if err != nil {
				panic(err)
			}
			return u.Str().String()
		}
	}
	panic(fmt.Sprintf("no constructor %s", v))
}

// host answers the members of an interface with a case's answers. Each is a value, as JSON of the member's type or in an
// arena, of which it returns a copy, or the bits that the member returns.
type host struct {
	iface   laze.Interface
	answers map[string]json.RawMessage
}

func (h *host) Interface() laze.Interface { return h.iface }

func (h *host) Run(_ context.Context, a *laze.Arena, member uint32, _ []laze.Arg) (uint64, error) {
	key := h.iface.Name() + "." + h.iface.MemberName(member)
	v, ok := h.answers[key]
	if !ok {
		return 0, &laze.CallError{Code: "call_failed", Message: "no answer for " + key}
	}
	t, ok := h.iface.MemberType(member)
	if !ok {
		panic("no case answers for a func that renders")
	}
	var raw struct {
		Bits  *uint64
		Arena *string
		Root  uint32
	}
	x, err := laze.Arg{}, error(nil)
	switch json.Unmarshal(v, &raw); {
	case raw.Bits != nil:
		return *raw.Bits, nil
	case raw.Arena != nil:
		x = t.At(laze.View{Arena: laze.OpenArena(lazetest.Must(hex.DecodeString(*raw.Arena))), Offset: raw.Root}).Arg
	default:
		x, err = decodeArg(lazetest.Arena(), t, v)
	}
	if err != nil {
		return 0, &laze.CallError{Code: "call_failed", Message: err.Error()}
	}
	if t.Pass() != laze.PassBits {
		x, err = t.Copy(a, x)
	}
	return x.Bits, err
}
