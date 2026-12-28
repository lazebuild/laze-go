package wasmhost_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"laze.build/laze"
	"laze.build/laze/examples/bookstore/gen/go/bookstore"
	"laze.build/laze/examples/bookstore/wasmhost"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazeguest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazewasm"
)

// suite is a suite of guests in laze/conformance/abi, which its README.md describes.
type suite struct {
	Schema, Interface string
	Cases             []struct {
		Name, WAT, Error string
		Info             []struct {
			Name, Hash string
			Import     bool
		}
		Host  bool
		Calls []struct {
			Member, Result, Error string
			Args, Written         []json.RawMessage
		}
	}
}

// readSuite reads the suite of name, and returns it with its interface.
func readSuite(name string) (s suite, x laze.Interface) {
	b := must(os.ReadFile("../../../.laze/conformance/abi/" + name))
	if err := json.Unmarshal(b, &s); err != nil {
		panic(err)
	}
	x, _ = must(lazetest.Build(s.Schema, lazetest.NoDocuments)).Interface(s.Interface)
	return s, x
}

// probe is the interface of guests.json.
var probe = func() laze.Interface {
	_, x := readSuite("guests.json")
	return x
}()

// echo is host code of a suite's interface: echo returns its text, and say writes it to its sink.
type echo struct{ x laze.Interface }

func (e echo) Interface() laze.Interface { return e.x }

func (echo) Height() uint32 { return 0 }

func (e echo) Call(_ context.Context, _ *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	if e.x.MemberName(member) == "say" {
		_, err := args[1].Sink.Write(args[0].Bytes)
		return err
	}
	s, err := out.Arena.NewString(string(args[0].Bytes))
	if err != nil {
		return err
	}
	out.PutStr(0, s)
	return nil
}

// must returns v, and panics, failing the test, if err is not nil.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// withInfo returns the module wat with the export of link info info, a list of funcInfo whose
// hash is that of the member of x it names, or zero, at 4096 with its pair at 4088.
func withInfo(wat string, x laze.Interface, entries []funcInfo) []byte {
	var a laze.Arena
	h := must(a.New(8, 4))
	list := must(lazeguest.NewFuncInfoList(&a, uint32(len(entries))))
	h.PutList(0, list.L)
	for i, e := range entries {
		f := list.At(uint32(i))
		f.SetName(must(a.NewString(e.name)))
		f.SetImport(e.imported)
		if j, ok := x.Member(e.hash); ok {
			for k, b := range x.Hash(j) {
				f.Hash().Set(uint32(k), b)
			}
		}
	}
	end := strings.LastIndexByte(wat, ')')
	return assemble(wat[:end] + `  (func (export "laze:guest/info#funcs") (result i32) (i32.const 4088))
  (data (i32.const 4088) "` + info(a.Bytes()) + `")
)`)
}

type funcInfo struct {
	name, hash string
	imported   bool
}

// errGone is the error of a sink that refuses its writes.
var errGone = errors.New("the reader is gone")

// writer is a sink that takes every write, or refuses every one.
type writer struct {
	bytes.Buffer
	refuse bool
}

func (w *writer) Write(b []byte) (int, error) {
	if w.refuse {
		return 0, errGone
	}
	return w.Buffer.Write(b)
}

// pieces is a source that gives each string as a piece, then the end.
type pieces []string

func (p *pieces) Read(b []byte) (int, error) {
	if len(*p) == 0 {
		return 0, io.EOF
	}
	n := copy(b, (*p)[0])
	if (*p)[0] = (*p)[0][n:]; (*p)[0] == "" {
		*p = (*p)[1:]
	}
	return n, nil
}

// given returns the argument of type t that a suite's JSON v gives, and for a sink a func that returns
// what it took as JSON.
func given(t laze.Type, v json.RawMessage) (laze.Arg, func() any) {
	var port struct {
		Sink, Values *bool
		Source       []string
	}
	var text string
	if json.Unmarshal(v, &text) == nil {
		return laze.Arg{Kind: laze.ArgText, Bytes: []byte(text)}, nil
	}
	if err := json.Unmarshal(v, &port); err != nil {
		panic(err)
	}
	switch {
	case port.Sink != nil:
		w := &writer{refuse: !*port.Sink}
		return laze.Arg{Kind: laze.ArgSink, Sink: laze.MakeSink(w)}, func() any { return w.String() }
	case port.Values != nil:
		took := []any{}
		put := func(v laze.View) error {
			took = append(took, string(must(new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Value{Type: t.Elem(), View: v}))))
			return nil
		}
		return laze.Arg{Kind: laze.ArgValues, Sink: laze.Sink{Values: laze.ValuesFunc(put)}}, func() any { return took }
	}
	return laze.Arg{Kind: laze.ArgSource, Source: (*pieces)(&port.Source)}, nil
}

// TestSuites runs laze/conformance/abi/guests.json and ports.json.
func TestSuites(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"guests.json", "ports.json"} {
		s, x := readSuite(name)
		for _, c := range s.Cases {
			t.Run(strings.TrimSuffix(name, ".json")+"/"+c.Name, func(t *testing.T) {
				module := assemble(c.WAT)
				if c.Info != nil {
					var entries []funcInfo
					for _, f := range c.Info {
						entries = append(entries, funcInfo{f.Name, f.Hash, f.Import})
					}
					module = withInfo(c.WAT, x, entries)
				}
				var imports []laze.Implementation
				if c.Host {
					imports = append(imports, echo{x})
				}
				in, err := wasmhost.Instantiate(ctx, module, imports...)
				var export laze.Implementation
				if err == nil {
					defer in.Close(ctx)
					export, err = in.Export(x)
				}
				if c.Error != "" {
					if err == nil || err.Error() != c.Error {
						t.Errorf("%v, want %s", err, c.Error)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				var a laze.Arena
				work := laze.Work{Memory: make([]byte, 1<<20)}
				for _, call := range c.Calls {
					j, _ := x.Member(call.Member)
					var args []laze.Arg
					var took []func() any
					for p, v := range call.Args {
						arg, f := given(x.ParamType(j, uint32(p)), v)
						if args = append(args, arg); f != nil {
							took = append(took, f)
						}
					}
					ty, returns := x.MemberType(j)
					var out laze.View
					if returns {
						out = must(ty.New(&a))
					}
					err := laze.Call(ctx, export, &work, j, args, out)
					switch {
					case call.Error == "refused":
						if e := (*laze.CallError)(nil); !errors.As(err, &e) || e.Code != "refused" || !errors.Is(err, errGone) {
							t.Errorf("%v, want refused for the sink's error", err)
						}
					case call.Error != "":
						if err == nil || err.Error() != call.Error {
							t.Errorf("%v, want %s", err, call.Error)
						}
					case err != nil:
						t.Fatal(err)
					case call.Result != "":
						if got := result(ty, out); got != call.Result {
							t.Errorf("%s, want %s", got, call.Result)
						}
					}
					for k, want := range call.Written {
						if got := must(json.Marshal(took[k]())); !equalJSON(got, want) {
							t.Errorf("wrote %s, want %s", got, want)
						}
					}
				}
			})
		}
	}
}

// equalJSON reports whether a and b are the same JSON value.
func equalJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// result returns the JSON of the result of type ty at out.
func result(ty laze.Type, out laze.View) string {
	return string(must(new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Value{Type: ty, View: out})))
}

// books is the host's shelf of one book.
type books struct{ book bookstore.Book }

func (b books) Find(_ context.Context, _ *laze.Work, in []byte, out bookstore.BookOption) error {
	if bytes.Equal(b.book.Path().Bytes(), in) {
		return laze.CopyAt(out.Init().VIEW, b.book.VALUE())
	}
	return nil
}

func newBooks() books {
	a := new(laze.Arena)
	b := must(bookstore.NewBook(a))
	b.SetPath(must(a.NewString("publishers/lazebuild/books/good-omens")))
	isbn := must(bookstore.NewStringList(a, 1))
	isbn.Set(0, must(a.NewString("978-0060853983")))
	b.SetIsbn(isbn)
	b.SetPrice(1099)
	b.SetPublished(true)
	b.SetEdition(1)
	authors := must(bookstore.NewAuthorList(a, 2))
	for i, name := range [][2]string{{"Terry", "Pratchett"}, {"Neil", "Gaiman"}} {
		au := authors.At(uint32(i))
		au.SetGivenName(must(a.NewString(name[0])))
		au.SetFamilyName(must(a.NewString(name[1])))
	}
	b.SetAuthor(authors)
	return books{b}
}

// guests returns the Rust guest of laze/examples/bookstore and the Go guest of go-guest, which it
// builds.
func guests(t *testing.T) map[string][]byte {
	rust, err := os.ReadFile("../../../.laze/examples/bookstore/bookstore_rust.wasm")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "bookstore_go.wasm")
	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", out, "../go-guest")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	goWasm, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{"rust": rust, "go": goWasm}
}

// TestGuests calls the Rust guest and the Go guest, each with a request in an arena of its own,
// which is contained, and with one after other bytes, which is copied.
func TestGuests(t *testing.T) {
	ctx := context.Background()
	want := [][2]string{
		{"publishers/lazebuild/books/good-omens", `{"ok":{"path":"publishers/lazebuild/books/good-omens","isbn":["978-0060853983"],"price":1099,"published":true,"edition":1,"author":[{"givenName":"Terry","familyName":"Pratchett"},{"givenName":"Neil","familyName":"Gaiman"}]}}`},
		{"publishers/lazebuild/books/missing", `{"error":{"code":"notFound","message":"publishers/lazebuild/books/missing not found"}}`},
		{"publishers/restricted/books/secret", `{"error":{"code":"permissionDenied","message":"no access to publishers/restricted/books/secret"}}`},
	}
	for name, module := range guests(t) {
		in, err := wasmhost.Instantiate(ctx, module, bookstore.ImplementShelf(newBooks()))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer in.Close(ctx)
		export, err := in.Export(bookstore.InterfaceBookstore)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		store, err := bookstore.NewBookstore(export)
		if err != nil {
			t.Fatal(err)
		}
		var out laze.Arena
		work := laze.Work{Memory: make([]byte, 1<<20)}
		for _, garbage := range []uint32{0, 13} {
			for _, w := range want {
				var a laze.Arena
				must(a.New(garbage, 1))
				req := must(bookstore.NewGetBookRequest(&a))
				req.SetPath(must(a.NewString("a path that the request no longer has")))
				req.SetPath(must(a.NewString(w[0])))
				for _, to := range []*laze.Arena{&out, &a} {
					res := must(bookstore.NewGetBookResult(to))
					if err := store.GetBook(ctx, &work, req, res); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					got, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, res.VALUE())
					if err != nil || string(got) != w[1] {
						t.Errorf("%s, %s, after %d bytes: %s, %v", name, w[0], garbage, got, err)
					}
				}
			}
		}
		// A call allocates nothing, with its import.
		req := must(bookstore.NewGetBookRequest(new(laze.Arena)))
		req.SetPath(must(req.VIEW.Arena.NewString(want[0][0])))
		if n := testing.AllocsPerRun(100, func() {
			out.Reset()
			if err := store.GetBook(ctx, &work, req, must(bookstore.NewGetBookResult(&out))); err != nil {
				t.Fatal(err)
			}
		}); n != 0 {
			t.Errorf("%s: %v allocations", name, n)
		}
	}
}

// A request whose path was set twice is not contained, so it crosses as a typed copy, without the
// first path.
func TestReplacedTextStaysBehind(t *testing.T) {
	var a, cp laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	req := must(bookstore.NewGetBookRequest(&a))
	req.SetPath(must(a.NewString("publishers/secret/books/first")))
	req.SetPath(must(a.NewString("publishers/lazebuild/books/good-omens")))
	b, err := lazewasm.Lower(bookstore.TypeGetBookRequest, laze.Arg{Kind: laze.ArgValue, Value: req.VIEW}, &work, &cp)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("secret")) || !bytes.Contains(b, []byte("lazebuild")) {
		t.Errorf("the bytes sent: %q", b)
	}
}

// back is host code that calls the export that once holds.
type back struct {
	once   sync.Once
	export laze.Implementation
}

func (b *back) Interface() laze.Interface { return probe }

func (b *back) Height() uint32 { return 0 }

func (b *back) Call(ctx context.Context, work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	return laze.Call(ctx, b.export, work, member, args, out)
}

var probeInfo = []funcInfo{{"example:abi/probe#echo", "echo", false}, {"example:abi/probe#point", "point", false}}

// Host code that calls back into the guest that called it fails busy, and the guest traps.
func TestBusy(t *testing.T) {
	ctx := context.Background()
	wat := `(module
  (import "example:abi/probe" "echo" (func $echo (param i32 i32 i32)))
  (memory (export "memory") 1)
  (func (export "cabi_realloc") (param i32 i32 i32 i32) (result i32) (i32.const 1024))
  (func (export "example:abi/probe#echo") (param $p i32) (param $n i32) (result i32)
    (call $echo (local.get $p) (local.get $n) (i32.const 16))
    (i32.const 16))
  (func (export "example:abi/probe#point") (result i32) (unreachable))
)`
	b := new(back)
	in, err := wasmhost.Instantiate(ctx, withInfo(wat, probe, probeInfo), b)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close(ctx)
	if b.export, err = in.Export(probe); err != nil {
		t.Fatal(err)
	}
	ty, _ := probe.MemberType(0)
	err = laze.Call(ctx, b.export, &laze.Work{Memory: make([]byte, 1<<20)}, 0, []laze.Arg{{Kind: laze.ArgText, Bytes: []byte("hi")}}, must(ty.New(new(laze.Arena))))
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Errorf("%v, want busy", err)
	}
}

// A guest whose cabi_realloc calls an import as it allocates, while the host serves one, fails busy.
func TestBusyInRealloc(t *testing.T) {
	ctx := context.Background()
	wat := `(module
  (import "example:abi/probe" "echo" (func $echo (param i32 i32 i32)))
  (memory (export "memory") 1)
  (func (export "cabi_realloc") (param $old i32) (param $size i32) (param $align i32) (param $new i32) (result i32)
    (if (i32.eqz (local.get $old)) (then (call $echo (i32.const 0) (i32.const 0) (i32.const 16))))
    (i32.const 1024))
  (func (export "example:abi/probe#echo") (param i32 i32) (result i32) (unreachable))
  (func (export "example:abi/probe#point") (result i32) (call $echo (i32.const 0) (i32.const 0) (i32.const 16)) (i32.const 16))
)`
	in, err := wasmhost.Instantiate(ctx, withInfo(wat, probe, probeInfo), echo{probe})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close(ctx)
	export, err := in.Export(probe)
	if err != nil {
		t.Fatal(err)
	}
	ty, _ := probe.MemberType(1)
	if err := laze.Call(ctx, export, &laze.Work{Memory: make([]byte, 1<<20)}, 1, nil, must(ty.New(new(laze.Arena)))); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Errorf("%v, want busy", err)
	}
}

// An argument that is not valid fails before the guest holds a buffer of the call, so any number of
// such calls leaves the guest as it was.
func TestRefusedArgumentsLeaveNoBuffer(t *testing.T) {
	ctx := context.Background()
	doc := `{"$schema":"laze:schema","$package":"example:two","flag":{"$type":"record","on":"bool"},` +
		`"two":{"$type":"interface","f":{"$type":"func","params":{"text":"string","flag":"flag"}}}}`
	x, _ := must(lazetest.Build(doc, lazetest.NoDocuments)).Interface("two")
	// The guest traps when it holds more buffers than its one call has.
	wat := `(module
  (memory (export "memory") 1)
  (global $held (mut i32) (i32.const 0))
  (func (export "cabi_realloc") (param $old i32) (param $size i32) (param $align i32) (param $new i32) (result i32)
    (if (i32.eqz (local.get $new)) (then
      (global.set $held (i32.add (global.get $held) (i32.const 0xffffffff)))
      (return (i32.const 0))))
    (global.set $held (i32.add (global.get $held) (i32.const 1)))
    (if (i32.gt_u (global.get $held) (i32.const 2)) (then unreachable))
    (i32.const 1024))
  (func (export "example:two/two#f") (param i32 i32 i32 i32))
)`
	in, err := wasmhost.Instantiate(ctx, withInfo(wat, x, []funcInfo{{"example:two/two#f", "f", false}}))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close(ctx)
	export, err := in.Export(x)
	if err != nil {
		t.Fatal(err)
	}
	work := laze.Work{Memory: make([]byte, 1<<20)}
	call := func(on byte) error {
		mem := laze.MakeArena([]byte{0, 0, 0, 0, 0, 0, 0, 0, on}, 9)
		args := []laze.Arg{{Kind: laze.ArgText, Bytes: []byte("hi")}, {Kind: laze.ArgValue, Value: laze.View{Arena: &mem, Offset: laze.Reserved}}}
		return laze.Call(ctx, export, &work, 0, args, laze.View{})
	}
	for range 3 {
		var e *laze.CallError
		if err := call(2); !errors.As(err, &e) || err.Error() != "call_failed: an argument is not valid: bad_bool at offset 8" {
			t.Errorf("%v", err)
		}
	}
	for range 3 {
		if err := call(1); err != nil {
			t.Error(err)
		}
	}
}
