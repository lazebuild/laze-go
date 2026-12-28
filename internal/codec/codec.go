// Package codec is what the codecs of laze values share. It has the parts that don't depend on the
// format: a type's layout nodes and JSON names, the input window and the open containers of a decoder,
// and the output and the walk of an encoder. A codec embeds Decoder and Encoder, and adds what reads
// and writes its format.
package codec

import (
	"unicode/utf8"

	"laze.build/laze/internal/order"
)

// MaxDepth is how many levels deep a value nests (laze spec/layout.md Validation), and so how deeply
// the containers of its encoding do.
const MaxDepth = 64

// None is a type, a field index or a position that names nothing.
const None = ^uint32(0)

// Code is a failure, or zero for none.
type Code uint8

const (
	Syntax Code = iota + 1
	BadUTF8
	TooLarge
	WrongType
	WrongLength
	OutOfRange
	DuplicateKey
	DuplicateFlag
	UnknownKey
	UnknownCase
	MissingField
	BadKey
	Unrepresentable
	BadBase64
	DepthLimit
	// Refused is a reader or a writer that failed, whose own error the caller gets.
	Refused
)

// codeNames are the codes as laze's specification names them.
var codeNames = [...]string{
	"", "syntax", "bad_utf8", "too_large", "wrong_type", "wrong_length", "out_of_range",
	"duplicate_key", "duplicate_flag", "unknown_key", "unknown_case", "missing_field", "bad_key",
	"unrepresentable", "bad_base64", "depth_limit", "refused",
}

func (c Code) String() string { return codeNames[c] }

// At returns the fault c of the value at offset.
func (c Code) At(offset uint32) Fault { return Fault{c, offset} }

// Fault is a decode failure: a code, zero for none, and the input offset of the value at fault.
type Fault struct {
	Code   Code
	Offset uint32
}

// Ok reports whether nothing failed.
func (f Fault) Ok() bool { return f.Code == 0 }

// NaN and NaN32 are the bits of the quiet NaN that a decoder writes for one whose bits the input
// doesn't have, fixed so that every library writes the same.
const (
	NaN   = 0x7ff8000000000000
	NaN32 = 0x7fc00000
)

// Class is what an untagged variant tells its cases apart by, the JSON class of a value.
type Class uint8

const (
	ClassNull Class = iota
	ClassBool
	ClassNumber
	ClassString
	ClassArray
	ClassObject
	// ClassBytes is a byte string, which takes the case that is a list of u8.
	ClassBytes
	// ClassNone is what starts no value, or one that no case takes.
	ClassNone
)

// Rune returns the one scalar value that the text b is, as the bits of a char.
func Rune(b []byte) (uint64, bool) {
	r, size := utf8.DecodeRune(b)
	return uint64(r), len(b) > 0 && size == len(b)
}

// AppendSegment appends the key k to the RFC 6901 pointer out.
func AppendSegment(out, k []byte) []byte {
	out = append(out, '/')
	for _, c := range k {
		switch c {
		case '~':
			out = append(out, '~', '0')
		case '/':
			out = append(out, '~', '1')
		default:
			out = append(out, c)
		}
	}
	return out
}

// firstRepeat returns the least word of the sorted words w whose key equals its predecessor's.
// That word is the entry, in input order, that first repeats an earlier key.
func firstRepeat(w []byte, keyOf func(uint32) order.Key) (uint32, bool) {
	n := uint32(len(w) / 4)
	best, found := uint32(0), false
	for i := uint32(1); i < n; i++ {
		if order.Compare(keyOf(order.Word(w, i-1)), keyOf(order.Word(w, i))) == 0 && (!found || order.Word(w, i) < best) {
			best, found = order.Word(w, i), true
		}
	}
	return best, found
}
