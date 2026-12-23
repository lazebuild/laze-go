package wasmlib

// liblazec.wasm comes from the release of laze in .laze. wasm2go translates it to package liblazec.
// Then the views of the built-in packages are generated again from the schemas of the same release.
//
//go:generate sh -c "cp ../../.laze/liblazec.wasm liblazec.wasm && shasum -a 256 liblazec.wasm | cut -d' ' -f1 > liblazec.wasm.sha256"
//go:generate sh ../wasm2go.sh liblazec.wasm liblazec
//go:generate sh -c "cd .. && sh builtin.sh"
