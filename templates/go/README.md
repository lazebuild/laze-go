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
import path of a package whose code is generated already, which the run does not write:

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
of another arena.

Sharing is for values in memory. `laze.Validate` fails a value that shares with `overlap`, so a
value to validate or to return from a host method shares nothing. `laze.Copy` of a value that
shares gives each field bytes of its own.

Only allocation fails. `NewT(a)` allocates a zero `T`, `NewTList(a, n)` a list of n zero elements,
`NewTBox(a)` a zero value to box, and `a.NewString(s)` and `a.NewBytes(b)` copies. Each returns
`laze.ErrTooLarge` if the arena has no room. Then the handle is set:

```go
var a laze.Arena
b, err := bookstore.NewBook(&a)
if err != nil {
	return err
}
path, err := a.NewString("publishers/lazebuild/books/good-omens")
if err != nil {
	return err
}
b.SetPath(path)
authors, err := bookstore.NewAuthorList(&a, 1)
if err != nil {
	return err
}
b.SetAuthor(authors)
b.SetPrice(1099)
```

A struct, option or fixed list inside a value has no write: it is written through the view its
read returns, as `b.Featured().Init().SetPrice(5)`. A list's `Set(i, v)` writes an element of
scalars or handles, and `At(i)` returns a view of an element that is a struct.

A map's entries are sorted by key, as validation requires. `Get` is a binary search, generated per
map with the key's compare. A map comes sorted from its builder, from `lazejson`,
`lazecbor` or from `laze.Copy` of a valid map. An entry's key has no write, so only a write through `x.VIEW` can
unsort it.

## Builders

A list of a length not known yet, and every map, comes from a builder. `BuildTList(a)` starts one
over `laze.Builder`. It stages elements on the arena's top and `Finish` copies them into one
allocation, sorting a map's entries by key and keeping the last of a repeated key, whole:

```go
isbn := bookstore.BuildStringList(&a)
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
counts := bookstore.BuildStringUint32Map(&a)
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

`Discard()` ends a builder without its list. After `Finish` it does nothing, so code that may
return early defers it:

```go
isbn := bookstore.BuildStringList(&a)
defer isbn.Discard()
```

`Append`, `Set` and `Insert` fail with `laze.ErrTooLarge`, staging nothing, past the arena's
`maxSize` or 2^28 bytes of elements. `Finish` fails the same way, and ends the builder.

## Values

Every struct, option and fixed list has `VALUE() laze.Value`: its view and the type of its
structure, which `laze.Validate`, `laze.Copy`, `lazejson`, `lazecbor` and `lazeprogram` take. `x.VIEW`
is the view. Map entries have no `VALUE()`. The runtime's names, `VIEW`, `VALUE` and `CASE`, are capitals,
which no schema name makes, so they never meet a field's read.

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

Each declared name `book` has `TypeBook`, a `laze.Type`. The JSON codec reads the type's layout
as it is, so it needs nothing built; a `lazejson.Codec` holds only its working memory, kept per
goroutine like a work arena for `lazeprogram`:

```go
var c lazejson.Codec
v, err := c.Unmarshal(bookstore.TypeBook, in, a) // v.Type is bookstore.TypeBook
b := bookstore.Book{VIEW: v.View}
out, err = c.MarshalAppend(out, &work, b.VALUE())
_, err = laze.Validate(&work, b.VALUE())
```

A `lazecbor.Codec` reads and writes CBOR in the same way. It writes the map form, which names each
field. Set its `Form` for the smaller array form, when the reader has the schema. `Unmarshal` takes
both:

```go
c := lazecbor.Codec{Form: lazecbor.Array}
msg, err := c.MarshalAppend(nil, &work, b.VALUE())
v, err := c.Unmarshal(bookstore.TypeBook, msg, a)
```

JSON follows links, so a value of a type that links to another writes as its target does.
`lazeprogram.NewRules(bookstore.TypeBook)` loads the rules of a type, and its `Check` takes a value
of that type and panics on any other. Containers of one structure share one Go type, so a
struct's `VALUE()` may carry another declaration's type and rules. An imported type renders as
the import's view, so an importer builds `api.Book{VIEW: v}`, and a declaration of an import's type
is an alias of that view, `type Book = api.Book`, whose `VALUE()` has `api.TypeBook`. Without rules
of its own that serves for `library.TypeBook`'s codec and rules. A declaration that refines an
import's type with rules is also an alias, `type Tagged = api.Book`, but only `TypeTagged` carries
its rules, so its value is `laze.Value{Type: library.TypeTagged, View: x.VIEW}`. A container of an
imported type is named by the import's alias and name: `ApiBookList`. An option of an import's
box, `ApiBoxedOption`, has `Get() (api.Boxed, bool)`, `Set(v api.Boxed)` and `Clear`.

An import's alias names its package. An alias that is a Go keyword or predeclared name, `init`, or a
name the file uses (`laze`, `context`, `iter`, `math`, `strconv`, `file`, and the generated methods'
parameters and locals), gets `_` after it: `map_`, `string_`.

A schema name is camelCase, so its Go name capitalizes the first letter: `givenName` is
`GivenName`, read by `GivenName()` and written by `SetGivenName(v)`. A read whose name starts with
the word `set` gets `_` after it, `SetBits_()` for `setBits`, so it is never a write's name. So
does one that `go vet` checks the signature of, as `ReadByte_()`. A schema name has no `_`, so
these meet no other read. A tuple's fields are `Item0()` and `SetItem0(v)`. An anonymous struct,
enum or flags type is named by its path, `[]` being `Item` (`status.suspended` is
`StatusSuspended`, `t1.0` is `T1_0`), or by the path plus `Value` when the path is a declared name.

Package-level names can collide: a declared name, `NewT`, `BuildT`, `TypeT`, a generated struct,
enum or flags type, `TCase`, an enum, case or flag constant, a container, builder or entry type, the
names of an interface's code, `Compiled` and `SchemaHash`. When two
make the same Go name, the output holds a line naming both sources, which doesn't compile:

```text
laze gen: type "statusCase" and the cases of "status" make the Go name StatusCase
```

## Interfaces

For each interface `catalog` of the package:

| Go | Is |
| --- | --- |
| `InterfaceCatalog` | the `laze.Interface` |
| `Catalog` | a Go interface for host code, with a method for each member |
| `ImplementCatalog(host Catalog) laze.Implementation` | an implementation that calls `host` |
| `CatalogClient`, `NewCatalogClient(impl)` | a typed client over any `laze.Implementation` of the interface |

Each method takes a `context.Context` first. A param is its scalar's Go type, `[]byte` for a
`string` or a `list` of `u8`, its own type for a trusted type, as `lazehtml.Html`, and its view or handle
for any other type. A call fails if a string is not UTF-8. A `sink` of `u8` is an `io.Writer`, any
other `sink` a `laze.Values`, which takes each value as a view, and a `source` an `io.Reader`. A host
method returns a scalar result with its error. A struct result is written through its last param,
`out`, a view in the call's `Out`, whose arena holds what it points to, and the method returns only an
error. A string, list, map or box result is allocated in its last param, `a`, the call's `Out`, and
returned. A method that resets `Out` panics. A value member is a method without params. A param named
as a param or local of the code, or as a Go keyword, gets `_` after it.

```go
type Catalog interface {
	Find(ctx context.Context, title []byte, out Book) error
	Count(ctx context.Context, format Format, shelf Shelf, inStock bool) (uint32, error)
	Name(ctx context.Context, a *laze.Arena) (laze.String, error)
	...
}
```

A result's handles must be of the call's `Out`: a host that returns a string of an argument copies
it, as `a.NewBytes(book.Title().Bytes())`, converted to `laze.String`.

`ImplementCatalog`'s `Call` checks the arguments with `laze.Interface.CheckArgs` before it calls
host code: their number and kinds, the range of a `bool`, `char` or enum, and each value in memory,
which it validates in the free space of the call's `Out`. A host method's error is the call's
error, unchanged, and a result with no room in `Out` fails `too_large`.

`NewCatalogClient` binds the client with `laze.Bind`, so it finds each member by name and fails if a
func hash differs. A client method takes the call's `*laze.Call` last, and returns the result: a
scalar, checked as `CheckScalar` does, `[]byte` for a `list` of `u8`, and a view of `Out` for anything
else in memory. Goroutines share a client, each with a `laze.Call` of its own, and a warm call allocates
nothing. Each call has all of the call's `Limits`, which are `laze.UntrustedLimits` of the size of its
arguments if nil.

```go
client, err := catalog.NewCatalogClient(catalog.ImplementCatalog(shop{}))
call := &laze.Call{Out: new(laze.Arena)}

call.Out.Reset()
book, err := client.Find(ctx, []byte("Dune"), call)
```

Reset `Out` before each call. A call adds its result to `Out`, so earlier results stay until you reset it.

`templates/go-wasm` writes a wasm guest's side of a world over this code.

## Checks

`internal/gencheck` checks that the generated code in this repository is what the templates
generate now, that the views of laze's conformance packages build and import only `laze`, that a
stale import fails to build, that colliding names are named in the output, and that
`templates/go-wasm` names packages as these templates do.
