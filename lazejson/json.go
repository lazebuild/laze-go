package lazejson

import (
	"bytes"
	"io"
	"strconv"
	"strings"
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

// Unmarshal decodes the JSON text that r reads, up to its end, as a value of t, and adds the value to a's
// values. On failure a's values are as they were. An error of r is returned as it is.
//
//	order, err := lazejson.Unmarshal(a, shop.TypeOrder, request.Body)
//
// It never has all of the text, which has at most 2^32 - 1 bytes. Beside the value, a holds what the decoder can't
// place yet, such as the items of a list that is still open, and a window on the text of 16 KiB, or a quarter of
// a's free bytes if that is less. A string of any length goes straight into the value. Three things need more than
// that:
//
//   - A number has to fit in the window, so it has at most 16 KiB.
//   - A key, and a string that isn't one in the value, such as the name of a case or base64, take their length in
//     a's free bytes until they are read.
//   - A tagged variant whose tag isn't its first member takes the length of the text up to the tag. Write the
//     tag first, as Marshal does.
//
// What a has no room for fails with too_large. So the length of a bounds the memory of a decode, whatever the
// length of the text. A short text can decode to a much larger value, as {} does to a record of many options.
func Unmarshal(a *laze.Arena, t laze.Type, r io.Reader) (laze.Value, error) {
	in := (*arena.Arena)(a)
	mark := in.Mark()
	defer in.Release(&mark)
	d := decoder{buf: in.Buf()}
	d.start(in, r)
	off, f := d.decode(t)
	switch {
	case d.err != nil:
		return laze.Value{}, d.err
	case !f.Ok():
		return laze.Value{}, &Error{f.Code.String(), int64(f.Offset)}
	}
	mark.OK = true
	return laze.Value{Type: t, View: laze.View{Arena: a, Offset: off}}, nil
}

// Marshal writes v, a valid value, to w as compact JSON, in pieces of at most 4 KiB. A type reached through
// links has its target's JSON mapping. An error of w is returned as it is.
//
//	err := lazejson.Marshal(response, a, order.VALUE())
//
// It works in a, and adds nothing there. It never has all of the text. a holds a piece of 4 KiB, or a quarter of
// a's free bytes if that is less, and 36 bytes for each level of the value. A list of entries whose keys are
// not in ascending order also takes 4 bytes for each entry, while it is checked for a repeated key. If a has no
// room for that, Marshal fails with too_large. A value that no JSON text decodes to, such as one of a trusted
// type, fails with unrepresentable.
//
// On failure, w has the start of the text, up to the Offset of an *Error. To send nothing before the whole
// text is known to be good, or to keep it as a value, write it to a's values first:
//
//	text, err := a.NewText(func(w io.Writer) error { return lazejson.Marshal(w, a, order.VALUE()) })
func Marshal(w io.Writer, a *laze.Arena, v laze.Value) error { return marshal(w, a, v, false) }

// MarshalHTML is Marshal for the script of an HTML page. It writes each <, > and & as \u003c, \u003e and
// \u0026, and each U+2028 and U+2029 as \u2028 and \u2029. Those appear only in strings, where the escape
// means the same, so the text can't end a script, open a comment, or end a line in older JavaScript.
func MarshalHTML(w io.Writer, a *laze.Arena, v laze.Value) error { return marshal(w, a, v, true) }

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
// /items/3/name. text is what Unmarshal read or Marshal wrote, up to off at least. Neither keeps its text, so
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

// Find returns the offset in text, valid JSON, of the value at RFC 6901 pointer at, if it has one.
func Find(text []byte, at string) (int, bool) {
	i := skipSpace(text, 0)
	var name []byte
	for _, part := range strings.Split(at, "/")[1:] {
		object := text[i] == '{'
		if !object && text[i] != '[' {
			return 0, false
		}
		i = skipSpace(text, i+1)
		for item := uint32(0); ; item++ {
			if text[i] == ']' || text[i] == '}' {
				return 0, false
			}
			if object {
				name = segment(text, seg{segKey, uint32(i)}, name[:0])
				i = skipSpace(text, skipSpace(text, stringEnd(text, i+1)+1)+1)
			} else {
				name = segment(text, seg{segIndex, item}, name[:0])
			}
			if string(name[1:]) == part {
				break
			}
			if i = skipValue(text, i); text[i] == ',' {
				i = skipSpace(text, i+1)
			}
		}
	}
	return i, true
}

// LineCol returns the place of offset off in text: its line and its column in bytes, from 1.
func LineCol(text []byte, off int) (line, col uint32) {
	before := text[:off]
	return uint32(bytes.Count(before, []byte{'\n'})) + 1, uint32(off - bytes.LastIndexByte(before, '\n'))
}

func skipSpace(text []byte, i int) int {
	for i < len(text) && isSpace(text[i]) {
		i++
	}
	return i
}

// skipValue returns the offset of the `,`, `]` or `}` after the value at i, in valid JSON.
func skipValue(text []byte, i int) int {
	for depth := 0; ; i++ {
		switch text[i] {
		case '"':
			i = stringEnd(text, i+1)
		case '[', '{':
			depth++
		case ',':
			if depth == 0 {
				return i
			}
		case ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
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
