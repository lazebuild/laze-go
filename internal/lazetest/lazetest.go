// Package lazetest holds helpers for laze-go's tests, with the conformance suites of the release of
// laze in .laze, which tools/laze.sh downloads.
package lazetest

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazejson"
)

// suiteDir is laze's conformance suites, which their README.md files describe.
var suiteDir = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "../../.laze/conformance")
}()

// ReadSuite decodes the suite file name, such as values/cases.json, into v.
func ReadSuite(t testing.TB, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(suiteDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}

// Short returns b, cut to 200 runes.
func Short(b []byte) string {
	if s := []rune(string(b)); len(s) > 200 {
		return string(s[:200]) + "..."
	}
	return string(b)
}

// Report fails with up to 50 mismatches, if there were any.
func Report(t *testing.T, what string, total int, errs []string) {
	t.Helper()
	if len(errs) == 0 {
		return
	}
	n := min(len(errs), 50)
	t.Errorf("%d of %d %s cases disagree with the corpus:\n%s", len(errs), total, what, strings.Join(errs[:n], "\n"))
}

func Unhex(t testing.TB, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Bundle is a compiled schema of laze/conformance/program, which its README.md describes.
type Bundle struct {
	Imports []int
	File    string
}

// LinkBundles links bundles, each of which comes after those it imports.
func LinkBundles(t testing.TB, bundles []Bundle) []*laze.Linked {
	ls := make([]*laze.Linked, len(bundles))
	for i, b := range bundles {
		var imports []*laze.Linked
		for _, j := range b.Imports {
			imports = append(imports, ls[j])
		}
		l := laze.Link(Unhex(t, b.File), imports)
		ls[i] = &l
	}
	return ls
}

// Arena returns an empty arena of 1 MiB with 2^24 steps.
func Arena() *laze.Arena { return laze.NewArena(make([]byte, 1<<20), 1<<24) }

// JSON returns v's JSON text.
func JSON(v laze.Value) (string, error) {
	var text strings.Builder
	err := lazejson.Marshal(&text, Arena(), v)
	return text.String(), err
}

// ArgJSON returns the JSON text of x, an argument or a result of type t.
func ArgJSON(t laze.Type, x laze.Arg) (string, error) {
	a := Arena()
	v, err := a.New(8, 8)
	if t.Pass() == laze.PassBits {
		v.PutU64(0, x.Bits)
	} else if x, err = t.Copy(a, x); err != nil {
		return "", err
	}
	switch {
	case t.Pass() == laze.PassRange:
		v.PutList(0, x.List())
	case t.Kind() == "box":
		v.PutBox(0, x.View())
	case t.Pass() == laze.PassPlace:
		v = x.View()
	}
	return JSON(laze.Value{Type: t, View: v})
}

// ArgOf returns v as an argument.
func ArgOf(v laze.Value) laze.Arg {
	switch {
	case v.Type.Pass() == laze.PassBits:
		return laze.Arg{Bits: v.Type.Bits(v.View)}
	case v.Type.Pass() == laze.PassRange:
		return v.View.List(0).Arg()
	case v.Type.Kind() == "box":
		return v.View.Deref().Arg()
	}
	return v.View.Arg()
}

// Copy adds a copy of v to a's values, and returns it.
func Copy(a *laze.Arena, v laze.Value) (laze.Value, error) {
	to, err := v.Type.New(a)
	if err != nil {
		return laze.Value{}, err
	}
	return laze.Value{Type: v.Type, View: to}, laze.CopyAt(to, v)
}

// MustPanic fails unless f panics.
func MustPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s didn't panic", what)
		}
	}()
	f()
}

// FieldOf returns the field named name of record t, dereferenced. It returns its offset and
// type from the layout, found by its expression's field names.
func FieldOf(t laze.Type, name string) (layout.NodeField, bool) {
	t = t.Deref()
	x := meta.Type{VIEW: laze.View{Arena: t.Linked.Schema.Arena, Offset: meta.NodeOf(t).Expr()}}
	r, ok := x.Record()
	if !ok {
		return layout.NodeField{}, false
	}
	for i, f := range r.Fields().All() {
		if f.Name().CompareString(name) == 0 {
			p, _ := meta.NodeOf(t).Shape().Record()
			return p.Fields().At(i), true
		}
	}
	return layout.NodeField{}, false
}

// Must returns v, and panics with err if it is not nil. A test fails on the panic, or Caught
// returns err.
func Must[T any](v T, err error) T {
	Check(err)
	return v
}

// Check panics with err if it is not nil, as Must does.
func Check(err error) {
	if err != nil {
		panic(err)
	}
}

// Caught runs f and returns the error that a Must or Check in it panicked with, or nil.
func Caught(f func()) (err error) {
	defer func() {
		if p := recover(); p != nil {
			e, ok := p.(error)
			if !ok {
				panic(p)
			}
			err = e
		}
	}()
	f()
	return nil
}
