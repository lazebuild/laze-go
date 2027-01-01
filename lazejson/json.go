package lazejson

import (
	"bytes"
	"io"
	"strconv"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
)

// maxDepth is how many levels deep a value nests (spec layout.md Validation), and so how deeply
// the arrays and objects of its JSON do.
const maxDepth = 64

// none is a type or field index that names nothing.
const none = ^uint32(0)

// code is a failure, or zero for none.
type code uint8

const (
	codeSyntax code = iota + 1
	codeBadUTF8
	codeTooLarge
	codeWrongType
	codeWrongLength
	codeOutOfRange
	codeDuplicateKey
	codeDuplicateFlag
	codeUnknownKey
	codeUnknownCase
	codeMissingField
	codeBadKey
	codeUnrepresentable
	codeBadBase64
	codeDepthLimit
)

// codeNames are the codes as laze's JSON mapping names them.
var codeNames = [...]string{
	"", "syntax", "bad_utf8", "too_large", "wrong_type", "wrong_length", "out_of_range",
	"duplicate_key", "duplicate_flag", "unknown_key", "unknown_case", "missing_field", "bad_key",
	"unrepresentable", "bad_base64", "depth_limit",
}

func (c code) String() string { return codeNames[c] }

// fault is a decode failure: a code, zero for none, and the offset in the text of the value at fault.
type fault struct {
	Code   code
	Offset uint32
}

func (f fault) Ok() bool { return f.Code == 0 }

// meter counts what an encode or a decode pays for: a step for each 8 bytes of the text and of the value's regions
// together. They are the regions that a copy of the value adds. So the decode of a compact text costs what the encode that wrote it did.
type meter struct {
	regions uint64 // the bytes of the regions so far
	paid    uint64 // steps
}

// pay pays for the regions so far and the first n bytes of the text, less what is paid.
func (m *meter) pay(a *arena.Arena, n uint64) bool {
	due := (n + m.regions + arena.StepBytes - 1) / arena.StepBytes
	if !a.Pay(due - m.paid) {
		return false
	}
	m.paid = due
	return true
}

// Error is a value the codec rejects. Code is the failure as laze's JSON mapping names it, such as
// "wrong_type". Offset is where the value at fault starts, in bytes, in the text that was read or written.
// Pointer and LineCol turn it into a place that a person can find.
type Error struct {
	Code   string
	Offset int64
}

func (e *Error) Error() string { return e.Code + " at byte " + strconv.FormatInt(e.Offset, 10) }

// Unwrap returns laze.ErrTooLarge for the code "too_large", and nil for any other.
func (e *Error) Unwrap() error {
	if e.Code == "too_large" {
		return laze.ErrTooLarge
	}
	return nil
}

// Decode decodes the JSON text that r reads, up to its end, as a value of t, and adds the value to a's values. On
// failure a's values are as they were. An error of r is returned as it is. The code of r has no use of a (laze.Arena).
//
// Use Unmarshal for a generated type. Decode is for a type that only the running program knows, and for one that is
// a string or a number. Marshal writes the value of either:
//
//	v, err := lazejson.Decode(a, shop.TypeName, request.Body)
//	name := laze.String(v.Arg.List())
//
// It never has all of the text, which has at most 2^32 - 1 bytes. Beside the value, a holds what the decoder can't
// place yet, such as the items of a list that is still open, and a window on the text of 16 KiB, or a quarter of
// a's free bytes if that is less. A string of any length goes straight into the value. Two things need more than
// that:
//
//   - A number has to fit in the window, so it has at most 16 KiB.
//   - A key, and a string that isn't one in the value, such as the name of a case or base64, take their length in
//     a's free bytes until they are read.
//
// The tag of a tagged variant has to be the first member of its object, as Marshal writes it. An object that
// starts with another member fails with missing_field.
//
// What a has no room for fails with too_large. So the length of a bounds the memory of a decode, whatever the
// length of the text. A short text can decode to a much larger value, as {} does to a record of many options. So a
// decode pays a step for each 8 bytes of the text and the value together, and fails with laze.ErrCostLimit if a has
// too few.
//
// Decode gives a Decoder what r reads until r ends. Use a Decoder where the text comes in pieces that the
// program is handed, such as the frames of a connection.
func Decode(a *laze.Arena, t laze.Type, r io.Reader) (laze.Value, error) {
	in := (*arena.Arena)(a)
	var d Decoder
	d.Reset(a, t)
	defer in.Release(&d.mark) // also if r panics
	for d.err == nil {
		b := d.AvailableBuffer()
		n, err := in.Read(r, b[:cap(b)])
		d.Write(b[:n])
		if err == io.EOF {
			break
		}
		if err != nil && d.err == nil {
			return laze.Value{}, err
		}
	}
	return d.Value()
}

// Unmarshal is Decode for a value of T, a generated type of any kind:
//
//	order, err := lazejson.Unmarshal[shop.Order](a, request.Body)
//	tags, err := lazejson.Unmarshal[shop.Tags](a, request.Body)
func Unmarshal[T laze.Generated[T]](a *laze.Arena, r io.Reader) (T, error) {
	var t T
	v, err := Decode(a, t.VALUE().Type, r)
	return t.WRAP(v.Arg), err
}

// Marshal writes v, a valid value, to w as compact JSON, in pieces of at most 4 KiB. A type reached through
// links has its target's JSON mapping. An error of w is returned as it is. The code of w has no use of a (laze.Arena).
//
//	err := lazejson.Marshal(response, a, order)
//
// It works in a, and adds nothing there. It never has all of the text. a holds a piece of 4 KiB, or a quarter of
// a's free bytes if that is less, 149 bytes, and 36 for each level of the value. A list of entries whose keys are
// not in ascending order also takes 4 bytes for each entry, while it is checked for a repeated key. If a has no
// room for that, Marshal fails with too_large. A value that no JSON text decodes to, such as one of a trusted
// type, fails with unrepresentable. It pays a step for each 8 bytes of the text and the value together, as Decode
// does, and fails with laze.ErrCostLimit if a has too few.
//
// On failure, w has the start of the text, up to the Offset if it is an *Error. To send nothing before the whole
// text is known to be good, or to keep it as a value, write it to a's values first:
//
//	text, err := a.NewText(16<<10, func(w io.Writer) error { return lazejson.Marshal(w, a, order) })
func Marshal[T laze.Typed](w io.Writer, a *laze.Arena, v T) error {
	return marshal(w, a, v.VALUE(), false)
}

// MarshalHTML is Marshal for the script of an HTML page. It writes each <, > and & as \u003c, \u003e and
// \u0026, and each U+2028 and U+2029 as \u2028 and \u2029. Those appear only in strings, where the escape
// means the same, so the text can't end a script, open a comment, or end a line in older JavaScript.
func MarshalHTML[T laze.Typed](w io.Writer, a *laze.Arena, v T) error {
	return marshal(w, a, v.VALUE(), true)
}

// pieceSize is the most bytes of the text that a Read of an Encoder gives, and so that Marshal has at a time.
const pieceSize = 4 << 10

// marshal writes each piece of v's text to w, whose code has no use of a.
func marshal(w io.Writer, a *laze.Arena, v laze.Value, html bool) error {
	in := (*arena.Arena)(a)
	end, free := in.End(), in.Free()
	defer in.SetEnd(end) // also if w panics
	piece := free[len(free)-min(pieceSize, len(free)/4):]
	in.SetEnd(end - uint32(len(piece)))
	var e Encoder
	e.Reset(a, v)
	e.HTML = html
	for {
		n, err := e.Read(piece)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := in.Write(w, piece[:n]); err != nil {
			return err
		}
	}
}

// segKind is what a pointer segment names.
type segKind uint8

const (
	segNone segKind = iota
	segKey
	segIndex
)

// seg is a pointer segment: none, the key whose `"` is at an offset of the text, or an index.
type seg struct {
	kind segKind
	n    uint32
}

type pointerLevel struct {
	seg    seg
	count  uint32
	object bool
}

// Pointer returns the RFC 6901 pointer of the value at the Offset off of an *Error in text, such as
// /items/3/name. text is what Decode read or Marshal wrote, up to off at least. Neither keeps its text, so
// the caller does.
func Pointer(text []byte, off int) string {
	text = text[:off]
	var stack [maxDepth]pointerLevel
	var depth int
	var pending, key seg
	wantKey := false
	for i := 0; i < len(text); {
		c := text[i]
		i++
		switch c {
		case '[', '{':
			stack[depth] = pointerLevel{pending, 0, c == '{'}
			depth++
			pending = seg{}
			if c == '[' {
				pending = seg{segIndex, 0}
			}
			wantKey = c == '{'
		case ']', '}':
			depth--
			pending = seg{}
		case ',':
			top := &stack[depth-1]
			top.count++
			pending = seg{segIndex, top.count}
			if top.object {
				pending = seg{}
			}
			wantKey = top.object
		case ':':
			pending = key
		case '"':
			end := stringEnd(text, i)
			if wantKey {
				key, wantKey = seg{segKey, uint32(i - 1)}, false
			} else if end < len(text) {
				pending = seg{}
			}
			i = end + 1
		case ' ', '\t', '\n', '\r':
		default:
			for i < len(text) && !isScalarEnd(text[i]) {
				i++
			}
			last := text[i-1]
			cut := c != 't' && c != 'f' && c != 'n' &&
				(last == '-' || last == '+' || last == '.' || last == 'e' || last == 'E')
			if i < len(text) || !cut {
				pending = seg{}
			}
		}
	}
	var buf [64]byte
	out := buf[:0]
	for _, l := range stack[:depth] {
		out = segment(text, l.seg, out)
	}
	return string(segment(text, pending, out))
}

// LineCol returns the place of offset off in text: its line and its column in bytes, from 1.
func LineCol(text []byte, off int) (line, col uint32) {
	before := text[:off]
	return uint32(bytes.Count(before, []byte{'\n'})) + 1, uint32(off - bytes.LastIndexByte(before, '\n'))
}

func isScalarEnd(c byte) bool {
	return c == ',' || c == ']' || c == '}' || c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// stringEnd returns the offset of the `"` closing the string whose body starts at i, or len(text).
func stringEnd(text []byte, i int) int {
	for i < len(text) {
		switch text[i] {
		case '\\':
			i += 2
		case '"':
			return i
		default:
			i++
		}
	}
	return len(text)
}

func segment(text []byte, s seg, out []byte) []byte {
	switch s.kind {
	case segIndex:
		out = append(out, '/')
		return strconv.AppendUint(out, uint64(s.n), 10)
	case segKey:
		end := stringEnd(text, int(s.n)+1)
		if end == len(text) {
			panic("laze: pointer key not closed")
		}
		out = append(out, '/')
		for b := text[s.n+1 : end]; len(b) > 0; {
			r, size := rune(b[0]), uint32(1)
			switch r {
			case '\\':
				r, size, _ = escape(b)
			case '~', '/':
			default:
				out = append(out, b[0])
				b = b[1:]
				continue
			}
			switch b = b[size:]; r {
			case '~':
				out = append(out, "~0"...)
			case '/':
				out = append(out, "~1"...)
			default:
				out = utf8.AppendRune(out, r)
			}
		}
	}
	return out
}
