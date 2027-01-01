// Package lazewasm is the call ABI of wasm guests (laze spec/abi.md): how a host and a guest call the
// members of an interface across a module's linear memory.
//
// A scalar passes as one core value. A string, a trusted type and a list of u8 pass as a pointer
// and a length over their bytes. Any other value passes as a pointer and a length over an arena that
// has it at laze.Reserved, so no pointer in it changes. A sink or a source passes as an fd, which the
// guest writes or reads with WASI.
//
// The package has the names and core signatures of funcs, and the side of the host, without I/O: a
// host gives it the guest's memory and funcs from its wasm runtime. The package lazeguest is the side
// of a guest written in Go.
package lazewasm

import (
	"strings"

	"laze.build/laze"
)

// ValType is a core wasm value type.
type ValType uint8

const (
	I32 ValType = iota
	I64
	F32
	F64
)

// String returns the type's name in the text format, such as "i32".
func (t ValType) String() string { return [...]string{"i32", "i64", "f32", "f64"}[t] }

var (
	i32   = []ValType{I32}
	i64   = []ValType{I64}
	f32   = []ValType{F32}
	f64   = []ValType{F64}
	bytes = []ValType{I32, I32}
)

// Params returns the core params of a param of type t: one for a scalar, an fd for a sink or a
// source, and a pointer and a length for any other type. The caller must not change the slice.
func Params(t laze.Type) []ValType {
	switch t.Pass() {
	case laze.PassPlace, laze.PassRange:
		return bytes
	}
	switch t.Kind() {
	case "s64", "u64":
		return i64
	case "f32":
		return f32
	case "f64":
		return f64
	}
	return i32
}

// Result returns the core result of a result of type t: a scalar, or the address of a pair, a
// pointer and a length, for a result in memory.
func Result(t laze.Type) ValType { return Params(t)[0] }

// ModuleName returns the wasm module name of the imports of x: its package name, "/", its name in
// kebab-case, and "@" and the version of a versioned package, such as example:shop/catalog@1.4.0.
func ModuleName(x laze.Interface) string {
	pkg, version, versioned := strings.Cut(x.Package(), "@")
	var b strings.Builder
	b.WriteString(pkg)
	b.WriteByte('/')
	kebab(&b, x.Name())
	if versioned {
		b.WriteByte('@')
		b.WriteString(version)
	}
	return b.String()
}

// FieldName returns the field name of a member named name: the name in kebab-case, such as
// get-order.
func FieldName(name string) string {
	var b strings.Builder
	kebab(&b, name)
	return b.String()
}

// ExportName returns the export name of member i of x: its module name, "#" and its field name,
// such as example:shop/catalog@1.4.0#get-order.
func ExportName(x laze.Interface, i uint32) string {
	return ModuleName(x) + "#" + FieldName(x.MemberName(i))
}

// kebab writes name, a camelCase name, in kebab-case: a "-" before each uppercase letter, which
// becomes lowercase.
func kebab(b *strings.Builder, name string) {
	for i := range len(name) {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('-')
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
}
