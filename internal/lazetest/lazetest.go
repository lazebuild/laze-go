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
	x, ok := meta.ExprOf(t)
	if !ok {
		return layout.NodeField{}, false
	}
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
