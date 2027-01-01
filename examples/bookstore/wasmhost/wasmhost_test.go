package wasmhost_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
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
	"laze.build/laze/internal/abi"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
)

// suite is a suite of guests in laze/conformance/abi, which its README.md describes.
type suite struct {
	Schema, Interface string
	Cases             []struct {
		Name, WASM, Error, Interface string
		Host                         bool
		Calls                        []struct {
			Member, Result, Error string
			Args, Written         []json.RawMessage
		}
	}
}

// readSuite reads the suite of name, and returns it with its schema.
func readSuite(name string) (s suite, l *laze.Linked) {
	b := must(os.ReadFile("../../../.laze/conformance/abi/" + name))
	if err := json.Unmarshal(b, &s); err != nil {
		panic(err)
	}
	return s, must(lazetest.Build(s.Schema, lazetest.NoDocuments))
}

// probe is the interface of guests.json.
var probe = func() laze.Interface {
	s, l := readSuite("guests.json")
	x, _ := l.Interface(s.Interface)
	return x
}()

// echo is host code of a suite's interface: echo and same return their argument, and say writes it to its sink.
type echo struct{ x laze.Interface }

func (e echo) Interface() laze.Interface { return e.x }

func (e echo) Run(_ context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	if e.x.MemberName(member) == "say" {
		_, err := args[1].Stream.(io.Writer).Write(args[0].List().Bytes())
		return 0, err
	}
	x, err := e.x.ParamType(member, 0).Copy(a, args[0])
	return x.Bits, err
}

// must returns v, and panics, failing the test, if err is not nil.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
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
	var object struct {
		Sink, Values *bool
		Source       []string
		Value        json.RawMessage
	}
	if v[0] == '"' {
		object.Value = v
	} else if err := json.Unmarshal(v, &object); err != nil {
		panic(err)
	}
	switch {
	case object.Value != nil:
		return must(lazejson.Decode(lazetest.Arena(), t, bytes.NewReader(object.Value))).Arg, nil
	case object.Sink != nil:
		w := &writer{refuse: !*object.Sink}
		return laze.Arg{Stream: w}, func() any { return w.String() }
	case object.Values != nil:
		took := []any{}
		put := func(x laze.Arg) error {
			took = append(took, must(lazetest.JSON(laze.Value{Type: t.Elem(), Arg: x})))
			return nil
		}
		return laze.Arg{Stream: laze.ValuesFunc(put)}, func() any { return took }
	}
	return laze.Arg{Stream: (*pieces)(&object.Source)}, nil
}

// TestSuites runs laze/conformance/abi/guests.json and ports.json.
func TestSuites(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"guests.json", "ports.json"} {
		s, l := readSuite(name)
		for _, c := range s.Cases {
			x, _ := l.Interface(cmp.Or(c.Interface, s.Interface))
			t.Run(strings.TrimSuffix(name, ".json")+"/"+c.Name, func(t *testing.T) {
				var imports []laze.Implementation
				if c.Host {
					imports = append(imports, echo{x})
				}
				in, err := wasmhost.Instantiate(ctx, must(hex.DecodeString(c.WASM)), imports...)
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
				a := lazetest.Arena()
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
					bits, err := laze.Call(ctx, a, export, j, args)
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
						if got := must(lazetest.JSON(laze.Value{Type: ty, Arg: laze.Arg{Arena: a, Bits: bits}})); !returns || got != call.Result {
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

// books is the host's shelf of one book.
type books struct{ book bookstore.Book }

func (b books) Find(_ context.Context, a *laze.Arena, path laze.String) (bookstore.BookOption, error) {
	found := must(bookstore.NewBookOption(a))
	if b.book.Path().Compare(path) != 0 {
		return found, nil
	}
	return found, laze.CopyAt(found.Init(), b.book)
}

func newBooks() books {
	a := lazetest.Arena()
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
func guests(t testing.TB) map[string][]byte {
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

// TestGuests calls the Rust guest and the Go guest, each with a request in an arena of its own and in that of
// the call.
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
		out := lazetest.Arena()
		for _, garbage := range []uint32{0, 13} {
			for _, w := range want {
				a := lazetest.Arena()
				must(a.New(garbage, 1))
				req := must(bookstore.NewGetBookRequest(a))
				req.SetPath(must(a.NewString("a path that the request no longer has")))
				req.SetPath(must(a.NewString(w[0])))
				for _, to := range []*laze.Arena{out, a} {
					res, err := store.GetBook(ctx, to, req)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					got, err := lazetest.JSON(res.VALUE())
					if err != nil || got != w[1] {
						t.Errorf("%s, %s, after %d bytes: %s, %v", name, w[0], garbage, got, err)
					}
				}
			}
		}
		// A call allocates nothing, with its import.
		req := must(bookstore.NewGetBookRequest(lazetest.Arena()))
		req.SetPath(must(req.VIEW.Arena.NewString(want[0][0])))
		if n := testing.AllocsPerRun(100, func() {
			out.Reset()
			if _, err := store.GetBook(ctx, out, req); err != nil {
				t.Fatal(err)
			}
		}); n != 0 {
			t.Errorf("%s: %v allocations", name, n)
		}
		// A request that the Go guest has no room for fails, also one that only leaves no room for the work, and the
		// next does not.
		if name == "go" {
			a := laze.NewArena(make([]byte, 8<<20), 1<<20)
			for _, n := range []int{1 << 20, 600 << 10} {
				a.Reset()
				long := must(bookstore.NewGetBookRequest(a))
				long.SetPath(must(a.NewString(strings.Repeat("a", n))))
				if _, err := store.GetBook(ctx, a, long); !errors.Is(err, laze.ErrTooLarge) {
					t.Errorf("a request of %d bytes: %v", n, err)
				}
				if _, err := store.GetBook(ctx, a, req); err != nil {
					t.Errorf("the request after it: %v", err)
				}
			}
		}
	}
}

// BenchmarkGetBook calls a guest, which calls the host's shelf.
func BenchmarkGetBook(b *testing.B) {
	ctx := context.Background()
	for name, module := range guests(b) {
		b.Run(name, func(b *testing.B) {
			in := must(wasmhost.Instantiate(ctx, module, bookstore.ImplementShelf(newBooks())))
			defer in.Close(ctx)
			store := must(bookstore.NewBookstore(must(in.Export(bookstore.InterfaceBookstore))))
			req := must(bookstore.NewGetBookRequest(lazetest.Arena()))
			req.SetPath(must(req.VIEW.Arena.NewString("publishers/lazebuild/books/good-omens")))
			a := laze.NewArena(make([]byte, 64<<10), 5<<20)
			b.ReportAllocs()
			for b.Loop() {
				a.Reset()
				if _, err := store.GetBook(ctx, a, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A request crosses as a typed copy, without the path that it no longer has.
func TestReplacedTextStaysBehind(t *testing.T) {
	a := lazetest.Arena()
	req := must(bookstore.NewGetBookRequest(a))
	req.SetPath(must(a.NewString("publishers/secret/books/first")))
	req.SetPath(must(a.NewString("publishers/lazebuild/books/good-omens")))
	b, err := abi.Lower(bookstore.TypeGetBookRequest, lazetest.Arena(), req.VIEW.Arg())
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

func (b *back) Run(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	return laze.Call(ctx, a, b.export, member, args)
}

// Host code that calls back into the guest that called it fails busy. The guest's echo calls the echo
// that it imports.
func TestBusy(t *testing.T) {
	ctx := context.Background()
	s, _ := readSuite("guests.json")
	var module []byte
	for _, c := range s.Cases {
		if c.Name == "a guest without room for the result of an import, which stays usable" {
			module = must(hex.DecodeString(c.WASM))
		}
	}
	b := new(back)
	in, err := wasmhost.Instantiate(ctx, module, b)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close(ctx)
	if b.export, err = in.Export(probe); err != nil {
		t.Fatal(err)
	}
	_, err = laze.Call(ctx, lazetest.Arena(), b.export, 0, []laze.Arg{must(lazetest.Arena().NewString("hi")).Arg()})
	if err == nil || err.Error() != "busy" {
		t.Errorf("%v, want busy", err)
	}
}
