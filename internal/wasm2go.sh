#!/bin/sh
# wasm2go.sh in.wasm pkg translates in.wasm to pkg/pkg.go with wasm2go, then removes the code go
# vet finds unreachable, which go vet -fix skips in a file marked generated.
set -e
out=$2/$2.go
go run github.com/ncruces/wasm2go@v0.4.25 -pkg "$2" < "$1" > "$out.tmp"
sed 1d "$out.tmp" > "$out"
go vet -unreachable -fix "./$2"
{ head -2 "$out.tmp"; cat "$out"; } > "$out.new"
mv "$out.new" "$out"
rm "$out.tmp"
