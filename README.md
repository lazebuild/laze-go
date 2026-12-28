<div align="center">

<img src="https://laze.build/laze.svg" alt="Laze" width="96">

# Laze for Go

**Bounded, typed values, read and written in place.**

[Website](https://laze.build) · [Get started](#get-started) · [Reference](https://pkg.go.dev/laze.build/laze) · [Guide](templates/go/README.md) · [Examples](examples)

</div>

Laze keeps the values of a request in an arena, a buffer with a byte limit. A schema gives their types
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
	"log"

	"example.com/hello/gen/hello"
	"laze.build/laze"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
)

func main() {
	rules, err := lazeprogram.NewRules(hello.TypeUser)
	if err != nil {
		log.Fatal(err)
	}
	reply, err := greet(rules, []byte(`{"name": "Ada"}`))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(reply)) // {"greeting":"Hello, Ada"}
}

func greet(rules *lazeprogram.Rules, request []byte) ([]byte, error) {
	// A server keeps these for each goroutine, and resets arena for each request.
	var arena laze.Arena                            // the request and its reply
	work := laze.Work{Memory: make([]byte, 64<<10)} // all that checking and writing it take
	var codec lazejson.Codec

	// Decode the JSON into the arena.
	value, err := codec.Unmarshal(hello.TypeUser, request, &arena)
	if err != nil {
		return nil, err
	}
	user := hello.User{VIEW: value.View}

	// Check the rules of the schema.
	for violation, err := range rules.Check(&work, value) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s: %s", violation.Path(), violation.Message)
	}

	// Build the reply. Allocate what a field points to, then set the field.
	reply, err := hello.NewReply(&arena)
	if err != nil {
		return nil, err
	}
	greeting, err := arena.NewString("Hello, " + user.Name().String())
	if err != nil {
		return nil, err
	}
	reply.SetGreeting(greeting)

	return codec.MarshalAppend(nil, &work, reply.VALUE())
}
```

A user with an empty name fails with `/name: value is required`. While you build a value, only an allocation can
fail, with `laze.ErrTooLarge`, when its arena is full. `laze.MakeArena(nil, 1<<20)` holds at most 1 MiB, which
bounds what a request and its reply can take.

## Lists

A list is allocated and then set, as a string is. A builder makes one of a length that is not known yet, as
`books.BuildStringList(&a)`:

```go
authors, err := books.NewAuthorList(&a, 2)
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

A schema declares funcs too, in interfaces. Each func reads its `in` and writes its `out`. For `greeter`, the
generated code has the Go interface `Greeter`, which your code implements:

```go
type greeter struct{}

func (greeter) Greet(ctx context.Context, work *laze.Work, in hello.User, out hello.Reply) error {
	greeting, err := out.VIEW.Arena.NewString("Hello, " + in.Name().String())
	if err != nil {
		return err
	}
	out.SetGreeting(greeting)
	return nil
}
```

`NewGreeter` returns a `Greeter` that calls any implementation. It is host code here, and it may be a Wasm
guest:

```go
g, err := hello.NewGreeter(hello.ImplementGreeter(greeter{}))
if err != nil {
	return err
}

reply, err := hello.NewReply(&arena)
if err != nil {
	return err
}
if err := g.Greet(ctx, &work, user, reply); err != nil {
	return err
}
fmt.Println(reply.Greeting())
```

You make the reply, so it is in the arena that you choose. `work` is only the memory that the call needs while it
runs.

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
set, err := lazeprogram.LoadSet(file, &pages.Compiled)
instance, err := lazeprogram.Instantiate(ctx, &work, set)
export, _ := instance.Export("pages")
site, err := pages.NewPages(export)

out := pages.PagesHomeOutput{Out: w, Reports: reports}
err = site.Home(ctx, &work, reply, out) // <h1>Hello, Ada</h1>
```

A set of HTML templates escapes each value for its place in the page. A value that is not safe there, such as
a `javascript:` link, is replaced, and `reports` gets a report of it. A render that takes too many steps stops
at a limit, which `work.Limits` sets, and one that needs more than `work.Memory` fails with
`laze.ErrTooLarge`. [`examples/pages`](examples/pages) is the whole program.

## Wasm guests

`templates/go-wasm` writes the exports of a guest in Go, which any Laze host can call:

```sh
go tool laze gen -t "$templates/go-wasm" -D importPath=example.com/hello/gen -D world=guest -o guest schema.json
```

```go
var memory [1 << 20]byte // all that a call runs in

func init() { exportGuest(memory[:], greeter{}) }

func main() {}
```

```sh
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o guest.wasm ./guest
```

To host guests, give [`lazewasm.Host`](https://pkg.go.dev/laze.build/laze/lazewasm#Host) the Wasm runtime
of your choice. [`examples/bookstore`](examples/bookstore) runs guests in Go and in Rust on wazero.

## Schemas at run time

Nothing needs generated code. `lazeschema.Build` compiles a schema while the program runs, and every
package takes its types as it takes generated ones:

```go
doc, err := lazeschema.Parse(schemaJSON)
shop, err := lazeschema.Build(doc)
item, _ := shop.Lookup("item")
value, err := codec.Unmarshal(item, text, &arena)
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
```

`lazeschema` and `cmd/laze` run Laze's own compiler, `liblazec.wasm`, which
[wasm2go](https://github.com/ncruces/wasm2go) translates to Go. `go generate ./internal/wasmlib` takes the
module from `.laze`.

## License

[MIT](LICENSE). [`LICENSE-THIRD-PARTY`](LICENSE-THIRD-PARTY) has the licenses of the parts that come from
other projects.
