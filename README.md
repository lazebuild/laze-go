<div align="center">

<img src="https://laze.build/laze.svg" alt="Laze" width="96">

# Laze for Go

**Bounded, typed values, read and written in place.**

[Website](https://laze.build) · [Get started](#get-started) · [Reference](https://pkg.go.dev/laze.build/laze) · [Guide](templates/go/README.md) · [Examples](examples)

</div>

Laze keeps the values of a request in an arena, a block of memory of a fixed size. A schema gives their types
and their rules, and generated code reads and writes each field where it is. A value decoded from JSON is
checked, rendered as HTML and passed to a Wasm guest as the bytes that it is, without a conversion.

laze-go needs no cgo, no Wasm runtime and no other module.

## Get started

Add the library and the `laze` tool to your module, here `example.com/hello`:

```sh
go get laze.build/laze
go get -tool laze.build/laze/cmd/laze
```

Describe your types in `schema.json`:

```json
{
  "$schema": "laze:schema",
  "$package": "example:hello",
  "user": {
    "$type": "record",
    "name": { "$type": "string", "$rules": ["required", "maxLength(32)"] }
  },
  "reply": {
    "$type": "record",
    "greeting": "string"
  },
  "greeter": {
    "$type": "interface",
    "greet": { "$type": "func", "params": { "who": "user" }, "result": "reply" }
  },
  "guest": { "$type": "world", "exports": ["greeter"] }
}
```

Generate their Go code, the package `example.com/hello/gen/hello`:

```sh
templates=$(go list -m -f '{{.Dir}}' laze.build/laze)/templates
go tool laze gen -t "$templates/go" -D importPath=example.com/hello/gen -o gen schema.json
```

Then decode a user, check it, and encode a reply:

```go
package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"example.com/hello/gen/hello"
	"laze.build/laze"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
)

func main() {
	// Once. Goroutines share the packages and their rules.
	packages, err := lazeprogram.Load(&hello.Compiled)
	if err != nil {
		log.Fatal(err)
	}
	rules := packages.Rules(hello.TypeUser)
	// Writes {"greeting":"Hello, Ada"}.
	if err := greet(rules, os.Stdout, strings.NewReader(`{"name": "Ada"}`)); err != nil {
		log.Fatal(err)
	}
}

func greet(rules *lazeprogram.Rules, response io.Writer, request io.Reader) error {
	// All the memory and all the steps that a request may take. A server keeps an arena for each
	// goroutine, and resets it for each request.
	arena := laze.NewArena(make([]byte, 64<<10), 5<<20)

	// Decode the JSON into the arena, as it is read.
	user, err := lazejson.Unmarshal[hello.User](arena, request)
	if err != nil {
		return err
	}

	// Check the rules of the schema.
	for violation, err := range rules.Check(arena, user) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s: %s", violation.Path(), violation.Message)
	}

	// Build the reply. Allocate what a field points to, then set the field.
	reply, err := hello.NewReply(arena)
	if err != nil {
		return err
	}
	greeting, err := arena.NewString("Hello, " + user.Name().String())
	if err != nil {
		return err
	}
	reply.SetGreeting(greeting)

	// Encode it as JSON, straight to the response.
	return lazejson.Marshal(response, arena, reply)
}
```

A user with an empty name fails with `/name: value is required`.

The arena is all that a request may use. Its memory never grows, and what doesn't fit fails with
`laze.ErrTooLarge`. The JSON of the request and of the response goes through it in small pieces, so it needs
room for the values only. It doesn't bound the length of that JSON, since a space takes no memory. A server
does, with `http.MaxBytesReader(w, r.Body, 1<<20)` as the request.

The arena also counts steps, because memory alone does not bound a request: a small rule can loop for a very
long time in a few bytes. The arena is the one thing that reaches all that a request runs, such as a template
that calls your code, which renders another one. So all of it shares one count. Each operation takes a step for
each 8 bytes that it reads or writes, and a check or a render also takes one for each instruction. One that needs
more steps than are left fails with `laze.ErrCostLimit`. Give 2^20 steps, and 2^6 more for each byte of memory:
`5<<20` for 64 KiB, and `65<<20` for 1 MiB.

## Lists

A list is allocated and then set, as a string is. A builder makes one of a length that is not known yet, as
`books.BuildStringList(a)`:

```go
authors, err := books.NewAuthorList(a, 2)
if err != nil {
	return err
}
book.SetAuthors(authors)

for i, author := range book.Authors().All() {
	fmt.Println(i, author.FamilyName())
}
```

[The guide](templates/go/README.md) has every type of a schema, and how to read and write it.

## Interfaces

A schema declares funcs too, in interfaces. Each takes an arena, and adds its result there. For `greeter`, the
generated code has the Go interface `Greeter`, which your code implements:

```go
type greeter struct{}

func (greeter) Greet(ctx context.Context, a *laze.Arena, user hello.User) (hello.Reply, error) {
	reply, err := hello.NewReply(a)
	if err != nil {
		return hello.Reply{}, err
	}
	greeting, err := a.NewString("Hello, " + user.Name().String())
	if err != nil {
		return hello.Reply{}, err
	}
	reply.SetGreeting(greeting)
	return reply, nil
}
```

`NewGreeter` returns a `Greeter` that calls any implementation. It is host code here, and it may be a Wasm
guest:

```go
g, err := hello.NewGreeter(hello.ImplementGreeter(greeter{}))
if err != nil {
	return err
}

reply, err := g.Greet(ctx, arena, user)
if err != nil {
	return err
}
fmt.Println(reply.Greeting())
```

A func that calls another passes on the arena that it got, so one block holds all that they need. A func can't
drop what its caller has there, and one that fails leaves nothing. A func whose result may be long writes it to a
sink, an `io.Writer` of its caller, as a template does.

## Templates

A template is a func that writes to a sink, and its code is text with expressions. This is
`templates/home.tmpl`:

```html
{% define home %}
<h1>{{ reply.greeting }}</h1>
{% end %}
```

The schema of a set of templates declares its funcs. It is `templates/package.json`:

```json
{
  "$schema": "laze:schema",
  "$package": "example:pages",
  "$use": { "hello": "example:hello", "html": "laze:html" },
  "pages": {
    "$type": "interface",
    "home": {
      "$type": "func",
      "params": {
        "reply": "hello.reply",
        "out": { "$type": "sink", "of": "html.html" },
        "reports": { "$type": "sink", "of": "html.report" }
      }
    }
  },
  "site": { "$type": "world", "exports": ["pages"] }
}
```

`laze gen` writes the Go code of the package, and `laze compile` checks the set, and writes it to one file, which
a program loads. `-use` is the schema of a package that it uses, and `-L` is where the code of one is:

```sh
go tool laze gen -t "$templates/go" -D importPath=example.com/hello/gen -use schema.json \
  -L laze:html=laze.build/laze/lazehtml -o gen templates/package.json
go tool laze compile --html -t templates -use schema.json -o pages.laze
```

```go
//go:embed pages.laze
var file []byte

// newSite loads the templates, once for all requests. The packages are those of pages.Compiled, which also have the
// rules of the types that it imports.
func newSite(ctx context.Context, packages *lazeprogram.Packages) (pages.Pages, error) {
	set, err := packages.LoadSet(file)
	if err != nil {
		return nil, err
	}
	// Values that the set imports would need an arena with memory to work in. This set imports none.
	instance, err := lazeprogram.Instantiate(ctx, new(laze.Arena), set)
	if err != nil {
		return nil, err
	}
	export, _ := instance.Export("pages")
	return pages.NewPages(export)
}
```

A render works in the arena of its request, as a check does:

```go
reports := laze.ValuesFunc(func(r lazehtml.Report) error {
	log.Print(r)
	return nil
})
err = site.Home(ctx, arena, reply, os.Stdout, reports) // <h1>Hello, Ada</h1>
```

A set of HTML templates escapes each value for its place in the page. A value that is not safe there, such as
a `javascript:` link, is replaced, and `reports` gets a report of it. `arena.NewText` keeps a page as a value of at
most the bytes that you say, instead of writing it out. [`examples/pages`](examples/pages) is the whole program.

## Wasm guests

`templates/go-wasm` writes the exports of a guest in Go, which any Laze host can call:

```sh
go tool laze gen -t "$templates/go-wasm" -D importPath=example.com/hello/gen -D world=guest -o guest schema.json
```

```go
var memory [1 << 20]byte

// All the memory and all the steps that a call may take.
func init() { exportGuest(memory[:], 65<<20, greeter{}) }

func main() {}
```

```sh
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o guest.wasm ./guest
```

To host guests, give [`lazewasm.Host`](https://pkg.go.dev/laze.build/laze/lazewasm#Host) the Wasm runtime
of your choice. [`examples/bookstore`](examples/bookstore) runs guests in Go and in Rust on wazero.

## Schemas at run time

Nothing needs generated code. `lazeschema.Build` compiles a schema while the program runs, and
`lazejson.Decode` returns a value of one of its types as a `laze.Value`. `lazejson.Marshal`, `laze.Validate` and
`Rules.Check` take one as they take a generated type, and its `Arg` is an argument of `laze.Call`:

```go
doc, err := lazeschema.Parse(schemaJSON)
shop, err := lazeschema.Build(doc)
itemType, _ := shop.Lookup("item")
item, err := lazejson.Decode(arena, itemType, request.Body)
```

`Uses` of a parsed document names the packages that it needs. Loading them is up to the program.

## Documentation

- [`laze`](https://pkg.go.dev/laze.build/laze): arenas, views, validation, copies and interfaces
- [`lazejson`](https://pkg.go.dev/laze.build/laze/lazejson): the JSON codec
- [`lazeprogram`](https://pkg.go.dev/laze.build/laze/lazeprogram): rules, templates and their limits
- [`lazeschema`](https://pkg.go.dev/laze.build/laze/lazeschema): the schema and template compilers
- [`lazehtml`](https://pkg.go.dev/laze.build/laze/lazehtml): text that is safe in a web page
- [`lazewasm`](https://pkg.go.dev/laze.build/laze/lazewasm) and
  [`lazeguest`](https://pkg.go.dev/laze.build/laze/lazeguest): the two sides of a Wasm call
- [The guide](templates/go/README.md) to generated code: how each type of a schema is read and written
- [The specification](https://github.com/lazebuild/laze/tree/main/spec) of schemas, layouts, JSON, rules
  and templates

## Development

`tools/laze.sh` downloads the release of [laze](https://github.com/lazebuild/laze) that `laze.version` names
into `.laze`. The tests read its conformance suites, and `go generate` runs its tool. Go's test cache does not
see those files, so use `-count=1`.

```sh
tools/laze.sh
go test -count=1 ./...
(cd examples/bookstore && go test -count=1 ./...)
go generate ./...
go test -run '^$' -bench . ./lazeprogram ./lazejson
(cd examples/bookstore && go test -run '^$' -bench . ./wasmhost)
```

`lazeschema` and `cmd/laze` run Laze's own compiler, `liblazec.wasm`, which
[wasm2go](https://github.com/ncruces/wasm2go) translates to Go. `go generate ./internal/wasmlib` takes the
module from `.laze`.

## License

[MIT](LICENSE). [`LICENSE-THIRD-PARTY`](LICENSE-THIRD-PARTY) has the licenses of the parts that come from
other projects.
