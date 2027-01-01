# Go views

```sh
laze() { go run laze.build/laze/cmd/laze "$@"; }
templates=$(go list -m -f '{{.Dir}}' laze.build/laze)/templates

laze gen -t "$templates/go" -D importPath=example.com/app/gen -o gen schema.json
```

in a module that requires laze-go, writes a Go package for the input package and for each package
it uses that is not built in: `gen/NAME/NAME.go`, its views and the code of its interfaces, and
`gen/NAME/NAME.laze`, the package's `.laze` file, which the code embeds. `NAME` is the package
name after its `:`, without `-` and without a version, and `importPath` is the Go import path of
the output directory. Generated code imports only laze-go's root package and the packages of the
packages it uses, and uses no generics: offsets, sizes and strides are constants.

`main.tmpl` holds `path` and `main`, `defs.tmpl` the defines they call, `interfaces.tmpl` the code of
interfaces, and `names.tmpl` the defines that make Go names, which `templates/go-wasm` has alike.
laze-go's built-in views in `internal` and the packages `lazehtml` and `lazeguest` come from
`internal/builtin.sh`.

`-use file` gives the document of a package that the input uses, and `-L name=location` the Go
import path of a package whose code is generated already, which the run does not write. That of
`laze:html` is `laze.build/laze/lazehtml`:

```sh
laze gen -t "$templates/go" -D importPath=example.com/app/gen \
  -use ../api/schema.json -L example:api=example.com/api/gen/api -o gen schema.json
```

A `-L` for the input itself gives its code another `NAME`, the last element of the location, which is
`importPath/NAME`. This writes `gen/shopapi/shopapi.go`, the package `shopapi`:

```sh
laze gen -t "$templates/go" -D importPath=example.com/app/gen \
  -L example:shop=example.com/app/gen/shopapi -o gen shop.json
```

| Schema | Go |
| --- | --- |
| record, tuple | `type Book struct{ VIEW laze.View }`: a read `X()` and a write `SetX(v)` per field |
| variant | the same, with `CASE() StatusCase`, constants `StatusCaseX`, and per case a read `X() (T, bool)`, or `X() bool` with no payload, and a write `SetX` |
| result | `Ok() (T, bool)`, `Error() (E, bool)`, `SetOk`, `SetError` |
| enum | `type Code uint8`, constants `CodeX`, `String()` |
| flags | `type Perms uint8`, constants `PermsX` as bits |
| string | `laze.String`, a handle |
| trusted type | its own handle of text, `lazehtml.Html`, which only `lazehtml` makes |
| list | `AuthorList`, `StringList`, handles: `Len`, `At(i)`, `Set(i, v)`, `All() iter.Seq2[uint32, T]`; indexes are `uint32` |
| fixed list | `Uint16List3`, a view: `Len`, `At(i)`, `Set(i, v)`, `All` |
| map | `StringUint32Map`, a handle of `StringUint32Entry`s with `Key()`, `Value()` and `SetValue`, sorted by key: `Len`, `At(i)`, `All`, `Get(k) (V, bool)` |
| option | `StringOption`, a view: `Get() (T, bool)`, `Set(v)` or `Init() T`, `Clear` |
| box | `AuthorBox`, a handle: `Get() T`, and `Set(v)` for a scalar or handle |
| declared list, option, box, map | the same, under its declared name: `Tags` |
| refinements, other declared names | type aliases: a refinement is its target's type, `type DataType = Type` |
| an import's type | its primitive, `laze.String`, or the import's type: `api.Book`, `api.Format` |

A type's `$doc` follows the sentence that says what the type is, and is the whole comment of an
alias. An anonymous container has none, since its Go type serves every container of its structure. A
record field's, tuple item's or payload case's `$doc` is the comment of its read and its write.

## Reading and writing

A struct, an option and a fixed list are views: 16 bytes, the arena and an offset. Writing one
writes its bytes. A string, list, map or box is a pointer to bytes elsewhere in the arena, and Go
has a handle for it: `laze.String`, or a generated `AuthorList`, `StringUint32Map` or `AuthorBox`.
Reading a pointer field returns its handle, and its write takes one, so two fields set to one
handle share what it points to, as two Go slices share an array. A write panics if the handle is
of another arena, or of an allocation that failed.

Sharing is for values in memory. `laze.Validate` fails a value that shares with `overlap`, and so
does a call whose argument or result shares. `laze.CopyAt` gives each field bytes of its own.

Only allocation fails. `NewT(a)` allocates a zero `T`, `NewTList(a, n)` a list of n zero elements,
`NewTBox(a)` a zero value to box, and `a.NewString(s)` and `a.NewBytes(b)` copies. Each returns
`laze.ErrTooLarge` if the arena has no room, and `NewString` returns `laze.ErrInvalidUTF8` for text that
is not UTF-8. Then the handle is set:

```go
a := laze.NewArena(make([]byte, 64<<10), 5<<20)
b, err := bookstore.NewBook(a)
if err != nil {
	return err
}
path, err := a.NewString("publishers/lazebuild/books/good-omens")
if err != nil {
	return err
}
b.SetPath(path)
authors, err := bookstore.NewAuthorList(a, 1)
if err != nil {
	return err
}
b.SetAuthor(authors)
b.SetPrice(1099)
```

A struct, option or fixed list inside a value has no write: it is written through the view its
read returns, as `rack.Featured().Init().SetPrice(5)`. A list's `Set(i, v)` writes an element of
scalars or handles, and `At(i)` returns a view of an element that is a struct.

A map's entries are sorted by key, as validation requires. `Get` is a binary search, generated per
map with the key's compare. A map comes sorted from its builder, from `lazejson` or from
a copy of a valid map. An entry's key has no write, so only a write through `x.VIEW` can
unsort it.

## Builders

A list of a length not known yet, and every map, comes from a builder. `BuildTList(a)` starts one
over `laze.Builder`. It stages elements on the arena's top and `Finish` copies them into one
allocation, sorting a map's entries by key and keeping the last of a repeated key, whole:

```go
isbn := bookstore.BuildStringList(a)
s, err := a.NewString("978-0060853983")
if err != nil {
	return err
}
if err := isbn.Append(s); err != nil {
	return err
}
list, err := isbn.Finish()
if err != nil {
	return err
}
b.SetIsbn(list)
counts := bookstore.BuildStringUint32Map(a)
if err := counts.Set("b", 2); err != nil {
	return err
}
```

| Container | Staging an element |
| --- | --- |
| list of scalars or handles | `Append(v) error` |
| list of structs | `Append() (T, error)` |
| map of scalar or handle values | `Set(k, v) error` |
| map of struct values | `Insert(k) (V, error)` |

Builders have pointer methods, so one is held in a variable until `Finish`. They nest last in,
first out: a builder started while another is open finishes before the other's next call, which
panics otherwise. A staged element's view is valid until its builder finishes, so a list built for
it is set before then. Like a view, a builder is stale after `Arena.Reset`.

`Append`, `Set` and `Insert` fail with `laze.ErrTooLarge`, staging nothing, if the arena has no room or
past 2^28 bytes of elements. `Finish` fails the same way, and ends the builder.

## Values

A struct, a list, a map, an option, a box, an enum and flags are each a `laze.Typed`. `lazejson.Unmarshal`
returns one, `lazejson.Marshal`, `laze.Validate` and `Rules.Check` take one as it is, and so does the func
that you give `laze.ValuesFunc`:

```go
tags, err := lazejson.Unmarshal[shop.Tags](a, r) // a list as the whole text
err = lazejson.Marshal(w, a, order.Tags())       // and one from an order
```

`x.VALUE()` is the value as a `laze.Value`: the type of its structure, and a `laze.Arg`, the form in which a
call passes any value. `WRAP` returns a `laze.Arg` as the Go type. `x.VIEW` is the view of a struct, an
option, a fixed list or a box, and `x.L` the handle of a list or a map. The runtime's names, `VIEW`,
`VALUE`, `WRAP` and `CASE`, are capitals, which no schema name makes, so they never meet a field's read.

```go
const SchemaHash = "sha256:…"

//go:embed library.laze
var file []byte

var Compiled = laze.Link(file, []*laze.Linked{&api.Compiled})

func _() { _ = map[bool]int{false: 0, api.SchemaHash == "sha256:…": 1} }

var (
	TypeBook   = laze.Type{Linked: &Compiled, Index: 0}
	TypeHolder = laze.Type{Linked: &Compiled, Index: 1}
	...
)
```

`file` is the package's `.laze` file (laze `spec/bundle.md`): one arena holding its document, its
layout, its program and its hash. `Compiled` is a `laze.Linked` from `laze.Link`, the file linked to
the `Compiled` of each package it uses. `Compiled.Lookup(name)` gives a declared type. A reference
to an import's type is an import stub, which `Type.Deref` follows. One function for each import
doesn't build when the import's `SchemaHash` is not the one the file was generated against:
regenerate the file. `lazeschema.Build` takes `lazeschema.DocumentOf(&Compiled)`, so a package that a
program builds at run time can use it.

JSON reads and writes a value by its type's layout as it is, so nothing is built or kept:

```go
b, err := lazejson.Unmarshal[bookstore.Book](a, r)
err = lazejson.Marshal(w, a, b)
err = laze.Validate(a, b)
```

`r` is any `io.Reader` and `w` any `io.Writer`, and neither text is ever whole in the arena. JSON
follows links, so a value of a type that links to another writes as its target does.

Each declared name `book` has `TypeBook`, a `laze.Type`. A string or a number has no Go type of its own that
could know it, so `lazejson.Decode` takes the `laze.Type` and returns a `laze.Value`, which each of these funcs
takes too:

```go
v, err := lazejson.Decode(a, shop.TypeName, r)
name := laze.String(v.Arg.List())
err = lazejson.Marshal(w, a, laze.Value{Type: shop.TypeName, Arg: name.Arg()})
```

The bytes of a value that was kept or sent are in an arena of `laze.OpenArena`. `shop.TypeOrder.Open(a, v)`
checks the value at the view `v` there and returns it as a `laze.Value`.

`lazeprogram.Load(&bookstore.Compiled)` loads a package, once for the whole program. The `Rules(bookstore.TypeBook)`
of what it returns are the rules of a type. Their `Check` takes a value of that type, or of one that it is based on,
and panics on any other.

A declaration that names another type, or refines it with rules, is an alias of it, `type Tagged =
api.Book`. So the `VALUE()` of a `library.Tagged` has `api.TypeBook`. Only `library.TypeTagged` carries
the rules of `tagged`, and `Rules(library.TypeTagged)` checks a `library.Tagged` with them.

Containers that no declaration names share one Go type for each structure. Their JSON is the same, but the
`VALUE()` of one may carry another's type and rules. So declare a list, `shop.Tags`, to check it on its own.
The check of the value that it is in needs no declaration.

An imported type renders as the import's view, `api.Book`. A container of an imported type is named by the
import's alias and name: `ApiBookList`. An option of an import's box, `ApiBoxedOption`, has
`Get() (api.Boxed, bool)`, `Set(v api.Boxed)` and `Clear`.

An import's alias names its package. An alias that is a Go keyword or predeclared name, `init`, or a
name the file uses (`laze`, `context`, `iter`, `math`, `strconv`, `file`, and the generated methods'
parameters and locals, as `ctx` and `a`), gets `_` after it: `map_`, `string_`.

A schema name is camelCase, so its Go name capitalizes the first letter: `givenName` is
`GivenName`, read by `GivenName()` and written by `SetGivenName(v)`. A read whose name starts with
the word `set` gets `_` after it, `SetBits_()` for `setBits`, so it is never a write's name. So
does a read or a func that `go vet` checks the signature of, as `ReadByte_()`. A schema name has no
`_`, so these meet no other name. A tuple's fields are `Item0()` and `SetItem0(v)`. An anonymous struct,
enum or flags type is named by its path, `[]` being `Item` (`status.suspended` is
`StatusSuspended`, `t1.0` is `T1_0`), or by the path plus `Value` when the path is a declared name.

Package-level names can collide: a declared name, `NewT`, `BuildT`, `TypeT`, a generated struct,
enum or flags type, `TCase`, an enum, case or flag constant, a container, builder or entry type, the
names of an interface's code, `Compiled` and `SchemaHash`. When two
make the same Go name, the output holds a line naming both sources, which doesn't compile:

```go
var _ int = "laze gen: type \"statusCase\" and the cases of \"status\" make the Go name StatusCase"
```

## Interfaces

For each interface `catalog` of the package:

| Go | Is |
| --- | --- |
| `Catalog` | a Go interface with a method for each member |
| `ImplementCatalog(host Catalog) laze.Implementation` | host code, as an implementation that anything can call |
| `NewCatalog(impl laze.Implementation) (Catalog, error)` | an implementation, as Go code that you can call |
| `InterfaceCatalog` | the `laze.Interface` |

Every method has one shape. It takes the arena that it works in, then the func's params, and returns the
func's result:

```go
type Catalog interface {
	Find(ctx context.Context, a *laze.Arena, title laze.String) (Book, error)
	Count(ctx context.Context, a *laze.Arena, format Format, shelf Shelf, inStock bool) (uint32, error)
	Restock(ctx context.Context, a *laze.Arena) error
	...
}
```

A param and a result are as in the tables above. A `source` is an `io.Reader`, a `sink` of `u8` or of a
trusted type is an `io.Writer`, and any other sink is a `laze.Values`. A param named as a param or local of
the code, an import's alias or a Go keyword, gets `_` after it. An argument is valid during the call, so host
code copies what it keeps, and doesn't keep a sink or a source.

```go
a := laze.NewArena(make([]byte, 64<<10), 5<<20)
c, err := catalog.NewCatalog(catalog.ImplementCatalog(shop{}))

title, err := a.NewString("Dune")
book, err := c.Find(ctx, a, title)
count, err := c.Count(ctx, a, catalog.FormatPaper, catalog.ShelfNew, true)
fmt.Println(book.Title(), count)
```

Host code allocates its result in `a`, and passes `a` on to what it calls:

```go
func (s shop) Find(ctx context.Context, a *laze.Arena, title laze.String) (catalog.Book, error) {
	found, err := s.library.Find(ctx, a, title)
	if err != nil {
		return catalog.Book{}, err
	}
	...
	return found, nil
}
```

A sink and a source are the caller's code. Once a write or a read fails, every later one fails with the same
error, and the call fails whatever the host code returns. The error is a `*laze.CallError` of the code `refused`,
which holds that of the caller, or `laze.ErrTooLarge` or `laze.ErrCostLimit` as it is. So host code returns at the
first error, and has nothing to undo. For a func `print` with a `sink` of `u8`:

```go
func (s shop) Print(ctx context.Context, a *laze.Arena, book catalog.Book, out io.Writer) error {
	_, err := io.WriteString(out, book.Title().String())
	return err
}
```

The arena never grows, and all that a call leads to takes its memory and its steps from the same one. A call
that needs more fails with `laze.ErrTooLarge` or `laze.ErrCostLimit`. What host code allocates and doesn't return
stays in `a` until its owner gives it back, with `Truncate` or `Reset`.

Host code may return a value that it didn't add to `a` itself, such as an argument, and the call copies it to `a`:

```go
func (s shop) Label(ctx context.Context, a *laze.Arena, key laze.String) (laze.String, error) {
	if word, ok := s.words[key.String()]; ok {
		return a.NewString(word)
	}
	return key, nil
}
```

A value that it did add points only to others that it added. So a field of a result is set to a copy of the
argument's title, which `a.NewString` makes, and not to the title itself.

A call checks the arguments before the code runs, and the result after it. `NewCatalog` finds each member by
name, and fails if a func hash differs. Goroutines may share a `Catalog`, each with an arena of its own.

`templates/go-wasm` writes a wasm guest's side of a world over this code.

## Checks

`internal/gencheck` checks that the generated code in this repository is what the templates
generate now, that the views of laze's conformance packages build and import only `laze`, that a
stale import fails to build, that colliding names are named in the output, and that
`templates/go-wasm` names packages as these templates do.
