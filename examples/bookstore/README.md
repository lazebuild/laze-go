# bookstore

The Go side of laze's bookstore example, [AEP-131](https://aep.dev/131/) Get. The schema, the
requests and the Rust guest are in `laze/examples/bookstore`. The host reads requests as JSON,
decodes each to a laze value, checks its rules, calls each guest's `bookstore` export over the call
ABI (`laze/spec/abi.md`) with its `shelf` import served by host code, and writes each result as
JSON.

| Path | Holds |
| --- | --- |
| `gen/go/bookstore` | `laze gen`'s views of `example:bookstore` and its `.laze` file, with the `Bookstore` and `Shelf` interfaces, their `Implement` funcs and their clients |
| `go-guest/guest_wasip1.go` | `laze gen`'s guest of the world `guest`, from `templates/go-wasm` |
| `go-guest/main_wasip1.go` | the guest's code: `Bookstore` over a `ShelfClient` of the host's shelf |
| `wasmhost` | laze-go's `lazewasm.Host` on wazero: `Instantiate` links a guest to host code of its imports, and `Export` gives a `laze.Implementation` that a client calls |
| `go-host` | the host |

It builds against this repository through a `replace`, and reads the release of laze that
`tools/laze.sh` downloads.

```sh
L=../../.laze/examples/bookstore
laze() { go run laze.build/laze/cmd/laze "$@"; }
laze gen -t ../../templates/go -D importPath=laze.build/laze/examples/bookstore/gen/go -o gen/go $L/schema.json
laze gen -t ../../templates/go-wasm -D importPath=laze.build/laze/examples/bookstore/gen/go -D world=guest -o go-guest $L/schema.json

GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o bookstore_go.wasm ./go-guest

go run ./go-host $L/bookstore_rust.wasm bookstore_go.wasm < $L/requests.jsonl
go test -count=1 ./... # laze/conformance/abi, and both guests
```

The output is that of `laze/examples/bookstore`, with a line for each guest. The tests assemble the
WAT guests of `guests.json` and `ports.json` in `laze/conformance/abi` themselves, build the Go
guest, and read the Rust guest from `$L`. The guest wasm is 184 KB in Rust and 2.6 MB in Go.
