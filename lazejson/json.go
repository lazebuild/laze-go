package lazejson

import (
	"bytes"
	"io"
	"math"
	"strconv"
	"strings"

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
	// codeRefused is a reader or a writer that failed, whose own error the caller gets.
	codeRefused
)

// codeNames are the codes as laze's JSON mapping names them.
var codeNames = [...]string{
	"", "syntax", "bad_utf8", "too_large", "wrong_type", "wrong_length", "out_of_range",
	"duplicate_key", "duplicate_flag", "unknown_key", "unknown_case", "missing_field", "bad_key",
	"unrepresentable", "bad_base64", "depth_limit", "refused",
}

func (c code) String() string { return codeNames[c] }

// fault is a decode failure: a code, zero for none, and the input offset of the value at fault.
type fault struct {
	Code   code
	Offset uint32
}

func (f fault) Ok() bool { return f.Code == 0 }

// maxBytes is the largest input, since offsets are uint32.
const maxBytes = math.MaxUint32

// Error is a value the codec rejects. Code is the failure as laze's JSON mapping names it, such as
// "wrong_type". Offset and Pointer are the byte offset and RFC 6901 pointer of the value at fault,
// in the input when unmarshalling and in the output when marshalling. UnmarshalRead keeps no text to
// find a pointer in, and leaves it empty.
type Error struct {
	Code    string
	Offset  int64
	Pointer string
}

func (e *Error) Error() string {
	return e.Code + " at " + strconv.Quote(e.Pointer) + " (offset " + strconv.FormatInt(e.Offset, 10) + ")"
}

// Unwrap returns laze.ErrTooLarge for the code "too_large", and nil for any other.
func (e *Error) Unwrap() error {
	if e.Code == "too_large" {
		return laze.ErrTooLarge
	}
	return nil
}

// Codec is the JSON codec's working memory: its decoder's and encoder's frames, and the schemas a
// call reaches. Its zero value is ready to use. It is for one goroutine and one call at a time, so
// a server keeps one per goroutine, with a work arena.
type Codec struct {
	d decoder
	e encoder
}

// Unmarshal decodes the JSON value in as a value of t, writing it into a. It stages what it can't
// place yet on a's top, and leaves the top as it was. On failure a's values are as they were. With
// an arena that has held the value, it allocates nothing.
//
// A short text can decode to a much larger value, as {} does to a record of many options. So decode
// the text of an untrusted sender into an arena with a max, from laze.MakeArena. A value that passes
// it fails with too_large.
func (c *Codec) Unmarshal(t laze.Type, in []byte, a *laze.Arena) (laze.Value, error) {
	off, f := c.d.decode(t, in, a)
	if !f.Ok() {
		return laze.Value{}, &Error{f.Code.String(), int64(f.Offset), pointer(in[:f.Offset])}
	}
	return laze.Value{Type: t, View: laze.View{Arena: a, Offset: off}}, nil
}

// UnmarshalRead decodes the JSON value that r reads up to its end, as Unmarshal does the same text in
// memory: it gives the same value, or an error of the same code and offset. An error of r is returned
// as it is.
//
// It reads through a window in the free space of work, an arena apart from a. The window is 16 KiB at
// first, and holds only what the decoder reads again: the string or number in progress, and the object
// a tagged variant is in while it looks for the tag. So the maxes of a and work bound a call, whatever
// r gives. If work can't hold the window, UnmarshalRead fails with too_large.
func (c *Codec) UnmarshalRead(t laze.Type, r io.Reader, work, a *laze.Arena) (laze.Value, error) {
	off, f, err := c.d.decodeFrom(t, r, (*arena.Arena)(work), a)
	if err != nil {
		return laze.Value{}, err
	}
	if !f.Ok() {
		return laze.Value{}, &Error{Code: f.Code.String(), Offset: int64(f.Offset)}
	}
	return laze.Value{Type: t, View: laze.View{Arena: a, Offset: off}}, nil
}

// MarshalAppend appends v, a valid value, to dst as compact JSON. A type reached through links has
// its target's JSON mapping. On failure dst is returned as it was.
//
// A value that no JSON text decodes to, such as one of a trusted type, fails with unrepresentable.
//
// An entries list whose keys are not in ascending order is checked for a repeated key in the free
// space of work, 4 bytes for each entry, and work is left with the values and top it had. If work
// can't hold them, MarshalAppend fails with too_large. With a dst and a work arena that have held
// the value, it allocates nothing.
func (c *Codec) MarshalAppend(dst []byte, work *laze.Arena, v laze.Value) ([]byte, error) {
	start := len(dst)
	out, code := c.e.encode(v.Type, v.View, dst, nil, (*arena.Arena)(work))
	if code != 0 {
		return out[:start], &Error{code.String(), int64(len(out) - start), pointer(out[start:])}
	}
	return out, nil
}

// MarshalWrite writes v to w as MarshalAppend gives it, in pieces of about 4 KiB, which the Codec
// gathers. On failure, what it wrote is the start of the text, which the caller discards. An error of
// w is returned as it is, and nothing is written after it.
func (c *Codec) MarshalWrite(w io.Writer, work *laze.Arena, v laze.Value) error {
	code, err := c.e.write(v.Type, v.View, w, (*arena.Arena)(work))
	if err != nil || code == 0 {
		return err
	}
	// The error's pointer is found in the text, which only a failure encodes again.
	_, err = c.MarshalAppend(nil, work, v)
	return err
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

// pointer returns the RFC 6901 pointer of the value that text, JSON so far, ends at. text is at
// most maxDepth deep, as it is before any error the codec reports, so the scan needs no checks.
func pointer(text []byte) string {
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
		body := make([]byte, end-int(s.n)-1)
		_, n, _ := unquote(text, s.n, body, math.MaxUint32)
		out = append(out, '/')
		for _, c := range body[:n] {
			switch c {
			case '~':
				out = append(out, '~', '0')
			case '/':
				out = append(out, '~', '1')
			default:
				out = append(out, c)
			}
		}
	}
	return out
}
