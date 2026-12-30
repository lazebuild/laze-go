package laze

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
)

// View is a position in an arena.
type View struct {
	Arena  *Arena
	Offset uint32
}

// At returns the view n bytes further on.
func (v View) At(n uint32) View { return View{v.Arena, v.Offset + n} }

// WRAP returns p. With it, the func of ValuesFunc can take a View.
func (v View) WRAP(p View) View { return p }

func (v View) bytes(n uint32) []byte { return v.Arena.in().Mem(v.Offset + n) }

// U8 to F64 read, and PutU8 to PutF64 write, the little-endian value n bytes past v.
func (v View) U8(n uint32) uint8   { return v.bytes(n)[0] }
func (v View) U16(n uint32) uint16 { return binary.LittleEndian.Uint16(v.bytes(n)) }
func (v View) U32(n uint32) uint32 { return binary.LittleEndian.Uint32(v.bytes(n)) }
func (v View) U64(n uint32) uint64 { return binary.LittleEndian.Uint64(v.bytes(n)) }

func (v View) PutU8(n uint32, x uint8)   { v.bytes(n)[0] = x }
func (v View) PutU16(n uint32, x uint16) { binary.LittleEndian.PutUint16(v.bytes(n), x) }
func (v View) PutU32(n uint32, x uint32) { binary.LittleEndian.PutUint32(v.bytes(n), x) }
func (v View) PutU64(n uint32, x uint64) { binary.LittleEndian.PutUint64(v.bytes(n), x) }

func (v View) Bool(n uint32) bool   { return v.U8(n) != 0 }
func (v View) F32(n uint32) float32 { return math.Float32frombits(v.U32(n)) }
func (v View) F64(n uint32) float64 { return math.Float64frombits(v.U64(n)) }

func (v View) PutBool(n uint32, x bool) {
	var b uint8
	if x {
		b = 1
	}
	v.PutU8(n, b)
}
func (v View) PutF32(n uint32, x float32) { v.PutU32(n, math.Float32bits(x)) }
func (v View) PutF64(n uint32, x float64) { v.PutU64(n, math.Float64bits(x)) }

// Clear zeroes the size bytes n bytes past v.
func (v View) Clear(n, size uint32) {
	b := v.bytes(n)
	clear(b[:size:len(b)])
}

// Str returns the string that the pointer and length n bytes past v give.
func (v View) Str(n uint32) String {
	h := v.bytes(n)
	return String{v.Arena, binary.LittleEndian.Uint32(h), binary.LittleEndian.Uint32(h[4:])}
}

// PutStr points the string n bytes past v at s. It panics if s is of another arena, or of none, as the handle of an
// allocation that failed is.
func (v View) PutStr(n uint32, s String) { v.PutList(n, List(s)) }

// List returns the list or map that the pointer and count n bytes past v give.
func (v View) List(n uint32) List { return List(v.Str(n)) }

// Elements returns the list whose n elements start at v, or the map whose n entries do.
func (v View) Elements(n uint32) List { return List{v.Arena, v.Offset, n} }

// PutList points the list or map n bytes past v at l. It panics as PutStr does.
func (v View) PutList(n uint32, l List) {
	same(v.Arena, l.arena)
	h := v.bytes(n)
	binary.LittleEndian.PutUint32(h, l.ptr)
	binary.LittleEndian.PutUint32(h[4:], l.n)
}

// Deref returns the view the pointer at v points to.
func (v View) Deref() View { return View{v.Arena, v.U32(0)} }

// PutBox points the box n bytes past v at target. It panics as PutStr does.
func (v View) PutBox(n uint32, target View) {
	same(v.Arena, target.Arena)
	v.PutU32(n, target.Offset)
}

const noArena = "laze: a handle of no arena, as that of an allocation that failed"

// same panics unless b, the arena of a handle, is a.
func same(a, b *Arena) {
	switch b {
	case a:
	case nil:
		panic(noArena)
	default:
		panic("laze: a handle of another arena")
	}
}

// Fixed returns element i of the fixed list of count elements at v. It panics if i is out of
// range.
func (v View) Fixed(i, count, size uint32) View {
	if i >= count {
		panic("laze: list index out of range")
	}
	return View{v.Arena, v.Offset + i*size}
}

// InitOption makes the option at v, size bytes long, hold a zero payload.
func (v View) InitOption(size uint32) {
	b := v.bytes(0)
	clear(b[:size:len(b)])
	b[0] = 1
}

// String is a string in an arena: the handle that NewString gives and that a string field is set
// to. Reading a string field gives its String, so another field set to it shares its bytes. A List
// of bytes from NewBytes converts to a String, which vouches that they are UTF-8. The zero String
// belongs to no arena.
type String struct {
	arena  *Arena
	ptr, n uint32
}

// Len returns the string's length in bytes. Offset returns where its bytes start in the arena.
func (s String) Len() uint32    { return s.n }
func (s String) Offset() uint32 { return s.ptr }

// Bytes returns the string's bytes without copying. The slice aliases the arena.
func (s String) Bytes() []byte { return List(s).Bytes() }

// String returns a copy of the string.
func (s String) String() string { return string(s.Bytes()) }

// CompareString orders the string's bytes against k's, unsigned, a prefix first.
func (s String) CompareString(k string) int {
	b := s.Bytes()
	for i := range min(len(b), len(k)) {
		if b[i] != k[i] {
			return cmp.Compare(b[i], k[i])
		}
	}
	return cmp.Compare(len(b), len(k))
}

// Compare orders the string's bytes against t's, unsigned, a prefix first.
func (s String) Compare(t String) int { return bytes.Compare(s.Bytes(), t.Bytes()) }

// List is the elements of a list or the entries of a map in an arena: the handle that
// Arena.NewList and a Builder give, and that a list or map field is set to. Generated code wraps
// it in a type of its own for each element type. The zero List belongs to no arena.
type List struct {
	arena  *Arena
	ptr, n uint32
}

// Len returns the number of elements. Offset returns where the first starts in the arena.
func (l List) Len() uint32    { return l.n }
func (l List) Offset() uint32 { return l.ptr }

// Index returns the view of element i, whose elements are size bytes apart. It panics if i is out
// of range.
func (l List) Index(i, size uint32) View {
	if i >= l.n {
		panic("laze: list index out of range")
	}
	return View{l.arena, l.ptr + i*size}
}

// View returns the view of where the elements start.
func (l List) View() View { return View{l.arena, l.ptr} }

// Bytes returns the elements of a list of u8 without copying. The slice aliases the arena.
func (l List) Bytes() []byte {
	if l.n == 0 {
		return nil
	}
	b := l.arena.in().Mem(l.ptr)
	return b[:l.n:len(b)][:l.n:l.n]
}
