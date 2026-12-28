// Package lazewasm is the call ABI of wasm guests (laze spec/abi.md): how a host and a guest call the
// members of an interface across a module's linear memory.
//
// A scalar passes as one core value. A string, a trusted type and a list of u8 pass as a pointer
// and a length over their bytes. Any other value passes as a pointer and a length over a contained
// value (laze spec/layout.md Contained values): a whole arena that holds it at laze.Reserved. So a
// copy into the other side's memory is one copy of bytes, and no pointer changes. A sink or a
// source passes as an fd, which the guest writes or reads with WASI.
//
// The package holds what both sides share, without I/O: the names and core signatures of funcs,
// and the conversions of arguments and results to and from bytes. A host reads and writes a
// guest's memory through its wasm runtime. The package lazeguest is the runtime of a guest
// written in Go.
package lazewasm

import (
	"encoding/binary"
	"strconv"
	"strings"
	"unicode/utf8"

	"laze.build/laze"
)

// MaxLen bounds the bytes that cross a call, which are fewer.
const MaxLen = 1 << 28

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
	i32    = []ValType{I32}
	i64    = []ValType{I64}
	f32    = []ValType{F32}
	f64    = []ValType{F64}
	region = []ValType{I32, I32}
)

// Params returns the core params of a param of type t: one for a scalar, an fd for a sink or a
// source, and a pointer and a length for any other type. The caller must not change the slice.
func Params(t laze.Type) []ValType {
	switch t.ArgKind() {
	case laze.ArgScalar:
	case laze.ArgSink, laze.ArgValues, laze.ArgSource:
		return i32
	default:
		return region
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

// Core returns the core value of a scalar of type t whose bits, as laze.Arg.Bits holds them, are bits.
// An i32 or an f32 is in the low 32 bits, and an integer narrower than that is extended to it (laze
// spec/abi.md Signature). A Guest's core value may have anything in the bits above, which this clears.
func Core(t laze.Type, bits uint64) uint64 {
	switch t.Kind() {
	case "s8":
		bits = uint64(int8(bits))
	case "u8":
		bits = uint64(uint8(bits))
	case "s16":
		bits = uint64(int16(bits))
	case "u16":
		bits = uint64(uint16(bits))
	case "s64", "u64", "f64":
		return bits
	}
	return uint64(uint32(bits))
}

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

func failed(message string) error { return &laze.CallError{Code: "call_failed", Message: message} }

var errTooLarge = &laze.CallError{Code: "too_large", Err: laze.ErrTooLarge}

// regionAt returns the n bytes at ptr of a memory mem. It fails call_failed if they are not all in
// it, or are MaxLen or more. Their end may pass 2^32.
func regionAt(mem []byte, ptr, n uint32) ([]byte, error) {
	if n >= MaxLen {
		return nil, failed("a region of " + strconv.FormatUint(uint64(n), 10) + " bytes, 2^28 or more")
	}
	if uint64(ptr)+uint64(n) > uint64(len(mem)) {
		return nil, failed("a region at " + strconv.FormatUint(uint64(ptr), 10) + " past the end of memory")
	}
	return mem[ptr:][:n], nil
}

// Pair returns the bytes of a result in memory, whose pair, a pointer and a length, is at addr of a
// memory mem. It fails call_failed if the pair or the bytes are not all in it, or
// the bytes are MaxLen or more.
func Pair(mem []byte, addr uint32) ([]byte, error) {
	_, b, err := pair(mem, addr)
	return b, err
}

// pair returns the region that the pair at addr of mem points to, and its bytes.
func pair(mem []byte, addr uint32) (held, []byte, error) {
	if uint64(addr)+8 > uint64(len(mem)) {
		return held{}, nil, failed("a pair at " + strconv.FormatUint(uint64(addr), 10) + " past the end of memory")
	}
	p := mem[addr:][:8]
	r := held{binary.LittleEndian.Uint32(p), binary.LittleEndian.Uint32(p[4:])}
	b, err := regionAt(mem, r.ptr, r.n)
	return r, b, err
}

// Arg returns the argument of type t, which is in memory, from b, the bytes that a call passed for
// it. Text must be UTF-8. A value is at laze.Reserved of b, and a is made the arena of b that holds
// it. A value is not validated here: the implementation validates what it reads.
//
// Text of a trusted type carries the trust of the side that sent it (laze spec/interface.md
// Trusted types).
func Arg(t laze.Type, b []byte, a *laze.Arena) (laze.Arg, error) {
	k := t.ArgKind()
	switch k {
	case laze.ArgText:
		if !utf8.Valid(b) {
			return laze.Arg{}, errText
		}
		return laze.Arg{Kind: k, Bytes: b}, nil
	case laze.ArgBytes:
		return laze.Arg{Kind: k, Bytes: b}, nil
	}
	least := laze.Reserved
	switch k {
	case laze.ArgList:
		least += 8
	case laze.ArgBox:
		least += 4
	}
	if len(b) < least {
		return laze.Arg{}, failed("a value of " + strconv.Itoa(len(b)) + " bytes, shorter than its type")
	}
	*a = laze.MakeArena(b, uint32(len(b)))
	return value(t, laze.View{Arena: a, Offset: laze.Reserved}), nil
}

// value returns the value v of type t, which is neither text nor bytes, as an argument.
func value(t laze.Type, v laze.View) laze.Arg {
	switch k := t.ArgKind(); k {
	case laze.ArgList:
		return laze.Arg{Kind: k, List: v.List(0)}
	case laze.ArgBox:
		return laze.Arg{Kind: k, Value: v.Deref()}
	}
	return laze.Arg{Kind: laze.ArgValue, Value: v}
}

var (
	mismatch = failed("the arguments are not those of the member")
	errText  = failed("text that is not UTF-8")
)

// Lower returns the bytes that arg, of type t in memory, passes as: the text, the bytes of a list
// of u8, or a contained value's arena. It validates a value, and copies one that is not contained, or
// that shares memory, into the start of work.Memory, which it takes. cp becomes the arena of the copy.
//
// It fails too_large if the bytes are MaxLen or more, or work has no room, and call_failed if arg is not
// valid. Text must be UTF-8.
func Lower(t laze.Type, arg laze.Arg, work *laze.Work, cp *laze.Arena) ([]byte, error) {
	return lower(t, arg, work, cp, "an argument")
}

// lower is Lower of arg, which errors call name.
func lower(t laze.Type, arg laze.Arg, work *laze.Work, cp *laze.Arena, name string) ([]byte, error) {
	if arg.Kind != t.ArgKind() {
		return nil, mismatch
	}
	b := arg.Bytes
	switch arg.Kind {
	case laze.ArgText:
		if !utf8.Valid(b) {
			return nil, errText
		}
	case laze.ArgBytes:
	default:
		a, err := t.ContainArg(work, arg, cp)
		if err == laze.ErrTooLarge {
			return nil, errTooLarge
		}
		if err != nil {
			return nil, failed(name + " is not valid: " + err.Error())
		}
		b = a.Bytes()
	}
	if len(b) >= MaxLen {
		return nil, errTooLarge
	}
	return b, nil
}

// LowerResult returns the bytes that v, a result in memory of type t, passes as, in the way that Lower
// does for an argument. They hold the result alone, and nothing else of v's arena.
func LowerResult(t laze.Type, v laze.View, work *laze.Work, cp *laze.Arena) ([]byte, error) {
	var arg laze.Arg
	switch k := t.ArgKind(); k {
	case laze.ArgText, laze.ArgBytes:
		arg = laze.Arg{Kind: k, Bytes: v.List(0).Bytes()}
	default:
		arg = value(t, v)
	}
	return lower(t, arg, work, cp, "the result")
}

// Lift writes the result in memory of type t, the bytes b that a call returned, to out, a zero value of
// t, and adds what it points to to out's arena. Text must be UTF-8. A value must be valid, so a caller
// that does not trust the other side validates it in b first.
//
// It fails too_large if out's arena has no room.
func Lift(t laze.Type, b []byte, out laze.View) error {
	switch t.ArgKind() {
	case laze.ArgText, laze.ArgBytes:
		if t.ArgKind() == laze.ArgText && !utf8.Valid(b) {
			return errText
		}
		l, err := out.Arena.NewBytes(b)
		if err != nil {
			return errTooLarge
		}
		out.PutList(0, l)
		return nil
	}
	from := laze.MakeArena(b, uint32(len(b)))
	if laze.CopyAt(out, laze.Value{Type: t, View: laze.View{Arena: &from, Offset: laze.Reserved}}) != nil {
		return errTooLarge
	}
	return nil
}
