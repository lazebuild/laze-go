package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"laze.build/laze/internal/lazegen"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// set is laze/conformance/gen/set: the template set pages, whose package uses shop.json.
const set = "../../.laze/conformance/gen/set"

// copySet copies pages to a new directory, which it returns, with shop.json beside it.
func copySet(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, f := range []string{"pages/package.json", "pages/pages.tmpl", "shop.json"} {
		b, err := os.ReadFile(filepath.Join(set, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(d, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// breakSet names an undeclared variable in the define order, at line 2, column 8 of pages.tmpl.
func breakSet(t *testing.T, pages string) {
	t.Helper()
	f := filepath.Join(pages, "pages.tmpl")
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, bytes.Replace(b, []byte("<h1>"), []byte("<h1>{{ nope }}"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
}

// laze check compiles a set with the documents -use gives, and gives its errors.
func TestCheck(t *testing.T) {
	d := copySet(t)
	pages, shop := filepath.Join(d, "pages"), filepath.Join(d, "shop.json")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-t", pages, "-use", shop}, "pages.order: a func that a template set exports ends with a sink of u8, and has no result"},
		{[]string{"-t", pages}, `package.json: load at "example:pages#/$use/shop": no document of example:shop`},
		{[]string{"--html", "-t", pages, "-use", shop}, ""},
		{[]string{"--html", "--html", "-t", pages}, checkUsage},
		{[]string{"-t", pages, "-use"}, checkUsage},
		{[]string{"-t", pages, "-t", pages}, checkUsage},
		{[]string{"-t", pages, "-o", "x"}, checkUsage},
	} {
		got := ""
		if err := compile(false, c.args); err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("%v: got %q, want %q", c.args, got, c.want)
		}
	}
	breakSet(t, pages)
	err := compile(false, []string{"--html", "-t", pages, "-use", shop})
	if e := (*lazeschema.SetError)(nil); !errors.As(err, &e) || e.Diagnostics[0].Label != "pages.tmpl" || e.Diagnostics[0].Line != 2 || e.Diagnostics[0].Col != 8 {
		t.Errorf("an undeclared name: %v", err)
	}
}

// laze compile writes the file LoadSet takes. A set with an error leaves the file as it was.
func TestCompile(t *testing.T) {
	d := copySet(t)
	pages, shop := filepath.Join(d, "pages"), filepath.Join(d, "shop.json")
	out := filepath.Join(d, "out", "pages.laze")
	if err := compile(true, []string{"-t", pages, "-use", shop}); err == nil || err.Error() != compileUsage {
		t.Errorf("without -o: got %v, want %s", err, compileUsage)
	}
	args := []string{"--html", "-t", pages, "-use", shop, "-o", out}
	if err := compile(true, args); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := lazegen.ReadDocuments([]string{filepath.Join(pages, "package.json"), shop})
	if err != nil {
		t.Fatal(err)
	}
	l, err := lazeschema.Build(docs[0], docs[1:]...)
	if err != nil {
		t.Fatal(err)
	}
	packages, err := lazeprogram.Load(l)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := packages.LoadSet(file); err != nil {
		t.Fatal(err)
	}
	breakSet(t, pages)
	if err := compile(true, args); err == nil {
		t.Fatal("a set with an error compiles")
	}
	if again, _ := os.ReadFile(out); string(again) != string(file) {
		t.Error("a failed compile changed the file")
	}
}

// The repository's generator sets compile with the packages every tool holds.
func TestCheckGenerators(t *testing.T) {
	if err := compile(false, []string{"-t", "../../templates/go"}); err != nil {
		t.Error(err)
	}
}
