// gencheck's tests run laze gen with templates/go over many packages and check that the code
// builds and depends on laze-go's root package alone, that it names each Go name once, and that the
// checked-in generated code is current. laze gen is internal/lazegen.
package gencheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"laze.build/laze/internal/lazegen"
	"laze.build/laze/internal/lazetest"
)

// root is laze-go's directory, and gen laze/conformance/gen.
var root, _ = filepath.Abs("../..")

var gen = filepath.Join(root, ".laze/conformance/gen")

// run runs laze gen with templates/go and args in dir.
func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	t.Chdir(dir)
	if err := lazegen.Run(append([]string{"-t", filepath.Join(root, "templates/go"), "-L", "laze:html=laze.build/laze/lazehtml"}, args...)); err != nil {
		t.Fatalf("laze gen %v: %v", args, err)
	}
}

// module writes a go.mod in dir for module name, which requires laze-go from root.
func module(t *testing.T, dir, name string) {
	t.Helper()
	mod := "module " + name + "\n\ngo 1.27\n\nrequire laze.build/laze v0.0.0\n\nreplace laze.build/laze => " + root + "\n"
	sum, _ := os.ReadFile(filepath.Join(root, "go.sum"))
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644); err != nil {
		t.Fatal(err)
	}
}

// goCmd runs the go command with args in dir and returns its output.
func goCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestGeneratedCurrent checks that regenerating the built-in packages' views, the offsets of
// laze:schema and laze:layout, the internal bookstore, maps and linked packages and the views of the
// examples changes nothing. The
// arguments are those of internal/builtin.sh, of each package's go:generate line and of the
// example's README.
func TestGeneratedCurrent(t *testing.T) {
	const i = "laze.build/laze/internal"
	tmp := t.TempDir()
	builtin := func(importPath, out, file string) {
		run(t, root, "-D", "importPath="+importPath, "-L", "laze:schema="+i+"/schema", "-L", "laze:layout="+i+"/layout",
			"-L", "laze:program="+i+"/program", "-L", "laze:guest=laze.build/laze/lazeguest", "-o", out, filepath.Join(".laze", file))
	}
	for _, f := range []string{"spec/schema.json", "spec/layout.json", "spec/program.json", "generator.json", "lib.json"} {
		builtin(i, filepath.Join(tmp, "internal"), f)
	}
	for _, f := range []string{"spec/schema.json", "spec/layout.json"} {
		if err := lazegen.Run([]string{"-t", "internal/offsets/templates", "-o", filepath.Join(tmp, "internal"), filepath.Join(".laze", f)}); err != nil {
			t.Fatal(err)
		}
	}
	builtin("laze.build/laze", tmp, "spec/html.json")
	builtin("laze.build/laze", tmp, "spec/info.json")
	run(t, filepath.Join(root, "internal/catalog"), "-D", "importPath="+i, "-o", filepath.Join(tmp, "internal"),
		filepath.Join(gen, "catalog.json"))
	run(t, filepath.Join(root, "internal/bookstore"), "-D", "importPath="+i, "-o", filepath.Join(tmp, "internal"), "schema.json")
	run(t, filepath.Join(root, "internal/maps"), "-D", "importPath="+i, "-o", filepath.Join(tmp, "internal"), "schema.json")
	run(t, filepath.Join(root, "internal/kinds"), "-D", "importPath="+i, "-o", filepath.Join(tmp, "internal"), "schema.json")
	run(t, filepath.Join(root, "internal/linked/api"), "-D", "importPath="+i+"/linked", "-o", filepath.Join(tmp, "internal/linked"), "schema.json")
	run(t, filepath.Join(root, "internal/linked/library"), "-D", "importPath="+i+"/linked", "-use", "../api/schema.json",
		"-L", "example:api="+i+"/linked/api", "-o", filepath.Join(tmp, "internal/linked"), "schema.json")
	run(t, root, "-D", "importPath=laze.build/laze/examples/bookstore/gen/go", "-o", filepath.Join(tmp, "examples/bookstore/gen/go"),
		".laze/examples/bookstore/schema.json")
	const examples = "laze.build/laze/examples"
	run(t, filepath.Join(root, "examples/hello"), "-D", "importPath="+examples+"/hello/gen", "-o", filepath.Join(tmp, "examples/hello/gen"), "schema.json")
	run(t, filepath.Join(root, "examples/books"), "-D", "importPath="+examples+"/books/gen", "-o", filepath.Join(tmp, "examples/books/gen"), "schema.json")
	run(t, filepath.Join(root, "examples/pages"), "-D", "importPath="+examples+"/pages/gen", "-use", "../hello/schema.json",
		"-L", "example:hello="+examples+"/hello/gen/hello", "-o", filepath.Join(tmp, "examples/pages/gen"), "templates/package.json")
	n := 0
	err := filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(tmp, p)
		want, _ := os.ReadFile(p)
		if have, err := os.ReadFile(filepath.Join(root, rel)); err != nil || !bytes.Equal(have, want) {
			t.Errorf("%s is stale; run go generate ./..., or for examples/bookstore the commands of its README", rel)
		}
		n++
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("%d files: %v", n, err)
	}
}

// TestGeneratedViewsBuild generates the views of each schema of laze/conformance/values and of
// laze/conformance/gen, and checks that they vet and depend on laze-go's root package alone.
func TestGeneratedViewsBuild(t *testing.T) {
	var corpus struct{ Schemas []string }
	lazetest.ReadSuite(t, "values/schemas.json", &corpus)
	dir := t.TempDir()
	for i, s := range corpus.Schemas {
		pkg := fmt.Sprintf("s%d", i)
		in := filepath.Join(dir, pkg+".json")
		if err := os.WriteFile(in, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, dir, "-D", "importPath=gencheck/"+pkg, "-o", filepath.Join(dir, pkg), in)
	}
	run(t, gen, "-D", "importPath=gencheck", "-o", dir, "basecase/schema.json")
	run(t, gen, "-D", "importPath=gencheck", "-o", dir, "extra.json")
	run(t, gen, "-D", "importPath=gencheck", "-o", dir, "catalog.json")
	run(t, gen, "-D", "importPath=gencheck", "-o", dir, "trusted.json")
	run(t, filepath.Join(gen, "linked"), "-D", "importPath=gencheck/linked", "-use", "api.json", "-use", "library.json",
		"-o", filepath.Join(dir, "linked"), "branch.json")
	run(t, filepath.Join(gen, "linked"), "-D", "importPath=gencheck/cycle", "-use", "api.json", "-o", filepath.Join(dir, "cycle"), "cycle.json")
	run(t, filepath.Join(root, ".laze/examples/bookstore"), "-D", "importPath=gencheck", "-o", dir, "schema.json")
	// Imports and params with names that a file of generated code uses otherwise, a param with the name of its
	// type's import, and a comment that is not a build constraint.
	var uses, funcs strings.Builder
	for i, name := range []string{"api", "args", "b", "bound", "c", "codeNames", "context", "ctx", "e", "err", "hi", "host", "iCaller",
		"iHost", "impl", "io", "k", "key", "laze", "m", "math", "member", "need", "ok", "r", "string", "v", "x"} {
		fmt.Fprintf(&uses, `,"%s":"example:api"`, name)
		fmt.Fprintf(&funcs, `,"f%d":{"$type":"func","params":{"%[2]s":"%[2]s.book","a":"f32","books":{"$type":"list","of":"%[2]s.book"},"byName":{"$type":"map","key":"string","value":"%[2]s.book"}},"result":"%[2]s.book"}`, i, name)
	}
	names := filepath.Join(dir, "names.json")
	if err := os.WriteFile(names, []byte(`{"$schema":"laze:schema","$package":"example:names","$use":{`+uses.String()[1:]+`},
		"code":{"$type":"enum","$doc":"Usage:\n+build none","cases":["a"]},
		"i":{"$type":"interface","readByte":{"$type":"func","params":{"to":{"$type":"sink","of":"u8"}},"result":"string"}`+funcs.String()+`}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, gen, "-D", "importPath=gencheck/names", "-use", "linked/api.json", "-o", filepath.Join(dir, "names"), names)
	module(t, dir, "gencheck")
	if out, err := goCmd(dir, "vet", "./..."); err != nil {
		t.Fatalf("go vet: %v\n%s", err, out)
	}
	checkDeps(t, dir, "./...")
	checkDeps(t, root, "./internal/bookstore", "./internal/kinds", "./internal/maps", "./internal/linked/...")
}

// checkDeps fails if generated packages depend on more of laze-go than its root package and what
// that uses. Views never need the resolver, programs or JSON.
func checkDeps(t *testing.T, dir string, pkgs ...string) {
	t.Helper()
	out, err := goCmd(dir, append([]string{"list", "-deps"}, pkgs...)...)
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, p := range strings.Fields(out) {
		for _, bad := range []string{"/lazeprogram", "/lazeschema", "/lazejson", "/wasmlib"} {
			if strings.Contains(p, bad) {
				t.Errorf("%s: generated code depends on %s", dir, p)
			}
		}
	}
}

// TestStaleImport checks that generated code fails to build when a package it uses is generated
// again from a changed document, at the use's hash check.
func TestStaleImport(t *testing.T) {
	dir := t.TempDir()
	apiDoc, err := os.ReadFile(filepath.Join(root, "internal/linked/api/schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(root, "internal/linked/library/schema.json")
	api := filepath.Join(dir, "api.json")
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(api, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	module(t, dir, "stale")
	write(apiDoc)
	run(t, dir, "-D", "importPath=stale", "-o", dir, api)
	run(t, dir, "-D", "importPath=stale", "-use", api, "-L", "example:api=stale/api", "-o", dir, lib)
	if out, err := goCmd(dir, "build", "./..."); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	write(bytes.Replace(apiDoc, []byte(`"isbn": "u64"`), []byte(`"isbn": "u64", "pages": "u32"`), 1))
	run(t, dir, "-D", "importPath=stale", "-o", dir, api)
	out, err := goCmd(dir, "build", "./...")
	if err == nil || !strings.Contains(out, "library.go") || !strings.Contains(out, "duplicate key") {
		t.Fatalf("a stale import builds: %v\n%s", err, out)
	}
}

// TestInputLocation checks that a -L for the input names its Go package, and that a guest which
// templates/go-wasm generates with the same -L builds over it.
func TestInputLocation(t *testing.T) {
	dir := t.TempDir()
	module(t, dir, "located")
	schema := filepath.Join(root, ".laze/examples/bookstore/schema.json")
	args := []string{"-D", "importPath=located/gen", "-L", "example:bookstore=located/gen/store"}
	run(t, dir, append(args, "-o", "gen", schema)...)
	args = append(args, "-t", filepath.Join(root, "templates/go-wasm"), "-D", "world=guest", "-o", "guest", schema)
	if err := lazegen.Run(args); err != nil {
		t.Fatal(err)
	}
	main := "package main\n\nfunc main() {}\n"
	if err := os.WriteFile(filepath.Join(dir, "guest/main.go"), []byte(main), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOS", "wasip1")
	t.Setenv("GOARCH", "wasm")
	if out, err := goCmd(dir, "vet", "./gen/store", "./guest"); err != nil {
		t.Fatalf("go vet: %v\n%s", err, out)
	}
}

// TestCollisions checks that two schema names that make one Go name are named in a line of the output
// that does not compile. The declarations alone may: the second type "stringBox" would read as the first.
func TestCollisions(t *testing.T) {
	for _, c := range []struct{ doc, want string }{
		{`"r": {"$type": "record", "x": {"$type": "list", "of": "string"}}, "stringList": "u8"`,
			`type "stringList" and the list at "r.x" make the Go name StringList`},
		{`"status": {"$type": "variant", "active": null}, "statusCase": "u8"`,
			`type "statusCase" and the cases of "status" make the Go name StatusCase`},
		{`"code": {"$type": "enum", "cases": ["notFound"]}, "codeNotFound": "u8"`,
			`type "codeNotFound" and case "notFound" of "code" make the Go name CodeNotFound`},
		{`"book": {"$type": "record", "x": "u8"}, "newBook": "u8"`,
			`the constructor of "book" and type "newBook" make the Go name NewBook`},
		{`"r": {"$type": "record", "x": {"$type": "record", "y": "u8"}}, "rX": "u8"`,
			`type "rX" and the record at "r.x" make the Go name RX`},
		{`"stringBox": {"$type": "box", "of": "u32"}, "r": {"$type": "record", "x": {"$type": "box", "of": "string"}}`,
			`type "stringBox" and the box at "r.x" make the Go name StringBox`},
		{`"stringBox": {"$type": "box", "of": "string"}, "r": {"$type": "record", "x": {"$type": "box", "of": "string"}}`, ``},
		{`"compiled": "u8"`, `the compiled package and type "compiled" make the Go name Compiled`},
		{`"t1": {"$type": "tuple", "items": [{"$type": "record", "a": "u8"}]}, "t10": {"$type": "record", "b": "u8"}`, ``},
	} {
		dir := t.TempDir()
		in := filepath.Join(dir, "s.json")
		doc, _ := json.Marshal("example:s")
		if err := os.WriteFile(in, []byte(`{"$schema": "laze:schema", "$package": `+string(doc)+`, `+c.doc+`}`), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, dir, "-D", "importPath=s", "-o", dir, in)
		out, err := os.ReadFile(filepath.Join(dir, "s", "s.go"))
		if err != nil {
			t.Fatal(err)
		}
		if c.want == "" {
			if bytes.Contains(out, []byte("laze gen: ")) {
				t.Errorf("%s: collision: %s", c.doc, out)
			}
		} else if !bytes.Contains(out, []byte("\nvar _ int = "+strconv.Quote("laze gen: "+c.want)+"\n")) {
			t.Errorf("%s: no collision %q", c.doc, c.want)
		}
	}
}

// TestGoWasmNames checks that templates/go-wasm names Go packages and names as templates/go does:
// its names.tmpl is the same file, and its defs of gpkg, ginput and glink are the same text.
func TestGoWasmNames(t *testing.T) {
	read := func(set, file string) string {
		b, err := os.ReadFile(filepath.Join(root, "templates", set, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if read("go", "names.tmpl") != read("go-wasm", "names.tmpl") {
		t.Error("templates/go-wasm/names.tmpl is not templates/go/names.tmpl")
	}
	goDefs, wasmDefs := read("go", "defs.tmpl"), read("go-wasm", "defs.tmpl")
	for _, name := range []string{"gpkg", "ginput", "glink"} {
		start := "{% define " + name + "("
		def := func(s string) string {
			i := strings.Index(s, start)
			if i < 0 {
				return ""
			}
			return s[i : i+strings.Index(s[i:], "{% end %}")]
		}
		if d := def(goDefs); d == "" || d != def(wasmDefs) {
			t.Errorf("templates/go-wasm defines %s otherwise", name)
		}
	}
}
