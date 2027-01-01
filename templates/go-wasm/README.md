# Go wasm guests

```sh
laze gen -t templates/go-wasm -D importPath=example.com/app/gen -D world=guest -o cmd/guest schema.json
```

writes `cmd/guest/guest_wasip1.go`, the side of the call ABI (laze `spec/abi.md`) of the world
`guest` of the input package, for a guest written in Go. It is a file of the guest's package
`main`, over the views and interfaces that `templates/go` writes to `importPath` and over laze-go's
package `lazeguest`. Its name keeps it out of every build but `wasip1`, as `//go:wasmimport` needs.

For a world that exports `bookstore` and imports `shelf`, it writes:

| Go | Is |
| --- | --- |
| `exportGuest(memory []byte, steps uint64, bookstoreHost bookstore.Bookstore)` | sets the memory that calls run in, the steps that one may take, and the host code of each interface the world exports. Call it from an `init` func. |
| `importShelf` | a `*lazeguest.Import`, the `laze.Implementation` of an import, which `bookstore.NewShelf` takes |
| `//go:wasmexport` funcs | each func of each export, and `laze:guest/info#funcs`, the guest's link info |
| `//go:wasmimport` funcs | each func of each import |

```go
var memory [1 << 20]byte

func init() { exportGuest(memory[:], 65<<20, store{}) }

func main() {}

var shelf, _ = bookstore.NewShelf(importShelf)
```

```sh
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o guest.wasm ./cmd/guest
```

The guest exports `cabi_realloc` from the package `lazeguest`. Calls allocate nothing beside `memory`.

A call that needs more than `memory` or `steps` fails with `too_large` or `cost_limit`, and the guest takes the next
call. An argument that just fits leaves no room for the work, so make `memory` several times the largest argument
that the host lets through.

A call traps on what breaks the ABI, and on any other error of host code. An instance is broken after a trap, so its
host makes a new one for the next call.

An import takes only the sinks and sources that the host gave the export that runs. With another, such as the
writer of `a.NewText`, it returns a `call_failed` error, since the host can't reach that. If the guest needs the
output of an import as a value, let the func return a `string`.

`names.tmpl` is `templates/go`'s, and `defs.tmpl` defines `gpkg`, `ginput` and `glink` as
`templates/go` does, which `internal/gencheck` checks. `testdata` is the golden output for laze's
bookstore example, which `internal/lazegen`'s tests check.
