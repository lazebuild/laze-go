// Package lazeschema builds packages from their schema documents, and compiles template sets.
//
// Parse reads a package's document, and Build compiles it with the documents it uses: it checks
// each, including its rules, and lays out each type. CompileSet compiles a package's template set
// to the .laze file that lazeprogram.LoadSet loads. None of them does I/O.
//
// The compiler is laze's own, liblazec.wasm, translated to Go by wasm2go.
package lazeschema
