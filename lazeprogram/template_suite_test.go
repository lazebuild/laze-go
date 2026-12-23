package lazeprogram_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	Limits          map[string]uint64
	Filtered        []string
	Output          *string
	Error           *string
	Steps, Bytes    *uint64
}

// templateSet is a set of a suite file: its package's document, and its sources by label.
type templateSet struct {
	Mode    string
	Package json.RawMessage
	Sources map[string]string
}

// rendered is what a case gives, as the suite writes it: its output and filtered values, or its
// error, and what the render spent if it reached the machine.
type rendered struct {
	Output   string
	Filtered []string
	Error    string
	Spent    *laze.Spent
}

// schemaDocs returns the schema documents in dir and the directories in it, by package name.
func schemaDocs(t *testing.T, dir string) map[string][]byte {
	docs := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".json" {
			return err
		}
		text, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		docs[packageOf(t, text)] = text
		return nil
	})
	if err != nil {
		t.Fatal(err)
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
// answers, and its export renders. The output, filtered values, error, steps and bytes must be the
// case's.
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
		for _, c := range suite.Cases {
			n++
			name := filepath.Base(p) + ": " + c.Name
			want := rendered{Filtered: c.Filtered}
			switch {
			case c.Output != nil:
				want.Output = *c.Output
			case c.Error != nil:
				want.Error = *c.Error
			}
			if c.Steps != nil {
				want.Spent = &laze.Spent{Steps: *c.Steps, Bytes: *c.Bytes}
			}
			if sets[c.Set] == nil {
				s := suite.Sets[c.Set]
				sets[c.Set] = compileSet(t, docs, &s)
			}
			got := run(t, sets[c.Set], &c)
			if !reflect.DeepEqual(got, want) {
				errs = append(errs, fmt.Sprintf("%s: got %s, want %s", name, show(got), show(want)))
			}
		}
	}
	if len(errs) > 0 {
		t.Errorf("%d of %d cases fail:\n%s", len(errs), n, strings.Join(errs, "\n"))
	}
}

func show(r rendered) string {
	s := fmt.Sprintf("{output %q filtered %q error %q", r.Output, r.Filtered, r.Error)
	if r.Spent != nil {
		s += fmt.Sprintf(" spent %d steps %d bytes", r.Spent.Steps, r.Spent.Bytes)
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

// run runs case c of the set s compiled to.
func run(t *testing.T, s *compiled, c *templateCase) rendered {
	failed := func(err error) rendered { return rendered{Error: err.Error()} }
	if s.err != nil {
		return failed(s.err)
	}
	set := s.set
	var impls []laze.Implementation
	for _, i := range set.Imports() {
		impls = append(impls, &host{i, c.Answers})
	}
	ctx := context.Background()
	in, err := lazeprogram.Instantiate(ctx, set, impls...)
	if err != nil {
		return failed(err)
	}
	iface, fn, _ := strings.Cut(c.Func, ".")
	export, ok := in.Export(iface)
	if !ok {
		t.Fatalf("no export %s", iface)
	}
	i := export.Interface()
	member, ok := i.Member(fn)
	if !ok {
		return failed(errors.New(iface + " has no func " + fn))
	}
	args, err := decodeArgs(i, member, c.Args)
	if err != nil {
		return failed(err)
	}
	var o lazeprogram.RenderOptions
	if c.Limits != nil {
		var n uint64
		_, hasSteps := c.Limits["steps"]
		_, hasBytes := c.Limits["bytes"]
		if !hasSteps || !hasBytes {
			for j, a := range args {
				pt := i.ParamType(member, uint32(j))
				n += 8 + size(t, a, pt)
			}
		}
		l := laze.UntrustedLimits(n)
		for k, v := range c.Limits {
			switch k {
			case "steps":
				l.Steps = v
			case "bytes":
				l.Bytes = v
			case "output":
				l.Output = uint32(v)
			case "depth":
				l.Depth = uint32(v)
			}
		}
		o.Limits = &l
	}
	var spent laze.Spent
	o.Spent = &spent
	var got rendered
	var out bytes.Buffer
	var work laze.Arena
	args = append(args, sinks(i, member, len(args), &out, func(v laze.View) error {
		got.Filtered = append(got.Filtered, lazehtml.Report{VIEW: v}.String())
		return nil
	})...)
	switch err := o.Render(ctx, export, &work, member, args); {
	case errors.Is(err, laze.ErrTooLarge):
		t.Fatal("the work arena is unbounded")
	case err != nil:
		got = rendered{Error: err.Error()}
	default:
		got.Output = out.String()
	}
	got.Spent = &spent
	return got
}

// sinks returns the arguments of the sinks that member of i takes after the first n: one of its output,
// out, and for a set that writes HTML one of its reports.
func sinks(i laze.Interface, member uint32, n int, out io.Writer, reports laze.ValuesFunc) []laze.Arg {
	args := []laze.Arg{{Kind: laze.ArgSink, Sink: out}}
	if p := i.Params(member); p > 0 && i.ParamType(member, p-1).ArgKind() == laze.ArgValues {
		args = append(args, laze.Arg{Kind: laze.ArgValues, Values: reports})
	}
	return args
}

// size returns the size of a past its 8, for the untrusted limits (spec/template.md Values).
func size(t *testing.T, a laze.Arg, pt laze.Type) uint64 {
	switch a.Kind {
	case laze.ArgText, laze.ArgBytes:
		return uint64(len(a.Bytes))
	case laze.ArgValue, laze.ArgList, laze.ArgBox:
		// The JSON decoder writes the value whole at Reserved, a list's header and a box's pointer too.
		at := a.Value
		if a.Kind == laze.ArgList {
			at = a.List.View()
		}
		at.Offset = laze.Reserved
		var work laze.Arena
		n, err := laze.Validate(&work, laze.Value{Type: pt, View: at})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	return 0
}

// nodeOf returns the layout node of the data node of t.
func nodeOf(t laze.Type) layout.Node { return meta.NodeOf(t.Deref()) }

// decodeArgs returns the arguments of member of i that the JSON values args give. An argument past
// the params is a scalar 0.
func decodeArgs(i laze.Interface, member uint32, args []json.RawMessage) ([]laze.Arg, error) {
	out := make([]laze.Arg, len(args))
	for j, v := range args {
		if uint32(j) >= i.Params(member) {
			continue
		}
		t := i.ParamType(member, uint32(j))
		decode := func(a *laze.Arena) (laze.Value, error) {
			x, err := new(lazejson.Codec).Unmarshal(t, v, a)
			var je *lazejson.Error
			if errors.As(err, &je) {
				return x, fmt.Errorf("argument %d: %s at %s", j+1, je.Code, strconv.Quote(je.Pointer))
			}
			return x, err
		}
		a := laze.Arg{Kind: t.ArgKind()}
		switch a.Kind {
		case laze.ArgText:
			var made string
			if v[0] == '{' {
				made = construct(t, v)
			} else if err := json.Unmarshal(v, &made); err != nil {
				return nil, err
			}
			a.Bytes = []byte(made)
		case laze.ArgBytes:
			var xs []uint8
			if err := json.Unmarshal(v, &xs); err != nil {
				return nil, err
			}
			a.Bytes = xs
		case laze.ArgScalar:
			var scratch laze.Arena
			x, err := decode(&scratch)
			if err != nil {
				return nil, err
			}
			a.Bits = bitsAt(x)
		default:
			x, err := decode(new(laze.Arena))
			if err != nil {
				return nil, err
			}
			switch a.Kind {
			case laze.ArgList:
				a.List = x.View.List(0)
			case laze.ArgBox:
				a.Value = x.View.Deref()
			default:
				a.Value = x.View
			}
		}
		out[j] = a
	}
	return out, nil
}

// bitsAt returns the bits of the scalar x.
func bitsAt(x laze.Value) uint64 {
	var bits uint64
	for q := range nodeOf(x.Type).Size() {
		bits |= uint64(x.View.U8(q)) << (8 * q)
	}
	return bits
}

// construct returns the text of trusted type t that the constructor v makes: {"known": s} of any,
// {"escape": s} of html or {"sanitize": s} of url.
func construct(t laze.Type, v json.RawMessage) string {
	var m map[string]string
	if err := json.Unmarshal(v, &m); err != nil || len(m) != 1 {
		panic(fmt.Sprintf("a constructor: %s", v))
	}
	var a laze.Arena
	for c, s := range m {
		switch {
		case c == "known":
			return s
		case c == "escape" && t.Deref() == lazehtml.TypeHtml:
			h, err := lazehtml.EscapeHtml(&a, s)
			if err != nil {
				panic(err)
			}
			return h.Str().String()
		case c == "sanitize" && t.Deref() == lazehtml.TypeUrl:
			u, err := lazehtml.SanitizeUrl(&a, s)
			if err != nil {
				panic(err)
			}
			return u.Str().String()
		}
	}
	panic(fmt.Sprintf("no constructor %s", v))
}

// host answers the members of an interface with a case's answers, as JSON of each member's type.
type host struct {
	iface   laze.Interface
	answers map[string]json.RawMessage
}

func (h *host) Interface() laze.Interface { return h.iface }

func (h *host) Height() uint32 { return 0 }

func (h *host) Call(_ context.Context, member uint32, _ []laze.Arg, call *laze.Call) (uint64, error) {
	key := h.iface.Name() + "." + h.iface.MemberName(member)
	v, ok := h.answers[key]
	if !ok {
		return 0, &laze.CallError{Code: "call_failed", Message: "no answer for " + key}
	}
	t, ok := h.iface.MemberType(member)
	if !ok {
		panic("no case answers for a func that renders")
	}
	call.Out.Reset()
	if nodeOf(t).Kind() == layout.NodeKindTrusted {
		text := construct(t, v)
		h, err := call.Out.New(8, 4)
		if err != nil {
			return 0, err
		}
		s, err := call.Out.NewString(text)
		if err != nil {
			return 0, err
		}
		h.PutStr(0, s)
		return 0, nil
	}
	x, err := new(lazejson.Codec).Unmarshal(t, v, call.Out)
	if err != nil {
		var je *lazejson.Error
		errors.As(err, &je)
		return 0, &laze.CallError{Code: "call_failed", Message: je.Code + " at " + strconv.Quote(je.Pointer)}
	}
	if x.View.Offset != laze.Reserved {
		panic("a result not at Reserved")
	}
	if t.ArgKind() != laze.ArgScalar {
		return 0, nil
	}
	return bitsAt(x), nil
}
