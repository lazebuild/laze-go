package lazecbor

import (
	"io"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/codec"
)

// Form is how a message holds records, variants, enums and flags. The zero Form is Map.
type Form uint8

const (
	// Map writes the names of fields, cases and flags, with the shape that a type's JSON has. A
	// reader needs no schema for it.
	Map Form = iota
	// Array writes fields in order, and cases and flags as numbers. A reader needs the schema for it.
	Array
)

// Error is a value the codec rejects. Code is the failure as laze's CBOR encoding names it, such as
// "wrong_type". Offset and Pointer are the byte offset and RFC 6901 pointer of the item at fault, in
// the input when unmarshalling and in the output when marshalling. UnmarshalRead keeps no input to
// find a pointer in, and leaves it empty.
type Error struct {
	Code    string
	Offset  int64
	Pointer string
}

func (e *Error) Error() string {
	return e.Code + " at " + strconv.Quote(e.Pointer) + " (offset " + strconv.FormatInt(e.Offset, 10) + ")"
}

// Codec is the CBOR codec: the options of its encoder, and its working memory, which is its decoder's and
// encoder's frames and the schemas a call reaches. Its zero value is ready to use, and encodes in the map
// form. It is for one goroutine and one call at a time, so a server keeps one per goroutine, with a work
// arena.
type Codec struct {
	// Form is the form that MarshalAppend and MarshalWrite write. Unmarshal takes both.
	Form Form

	d decoder
	e encoder
}

// Unmarshal decodes the CBOR item in as a value of t, writing it into a. It takes both forms. It
// stages what it can't place yet on a's top, and leaves the top as it was. On failure a's values are
// as they were. With an arena that has held the value, it allocates nothing.
//
// A short message can decode to a much larger value, as an empty map does to a record of many options.
// So decode the message of an untrusted sender into an arena with a max, from laze.MakeArena. A value
// that passes it fails with too_large. A max does not bound the time, because a message can repeat a
// member. The time grows at most with the length of the message times the number of fields of the widest
// record.
func (c *Codec) Unmarshal(t laze.Type, in []byte, a *laze.Arena) (laze.Value, error) {
	off, f := c.d.decode(t, in, a)
	if !f.Ok() {
		return laze.Value{}, &Error{f.Code.String(), int64(f.Offset), pointer(in[:f.Offset])}
	}
	return laze.Value{Type: t, View: laze.View{Arena: a, Offset: off}}, nil
}

// UnmarshalRead decodes the CBOR item that r reads up to its end, as Unmarshal does the same message in
// memory: it gives the same value, or an error of the same code and offset. An error of r is returned
// as it is.
//
// It reads through a window in the free space of work, an arena apart from a. The window is 16 KiB at
// first, and holds only what the decoder reads again: the name or the text of a char in progress, and
// the map a tagged variant is in while it looks for the tag. So the maxes of a and work bound the memory
// of a call, whatever r gives. If work can't hold the window, UnmarshalRead fails with too_large.
func (c *Codec) UnmarshalRead(t laze.Type, r io.Reader, work, a *laze.Arena) (laze.Value, error) {
	in := c.d.Open(r, (*arena.Arena)(work))
	defer c.d.Close()
	off, f := c.d.decode(t, in, a)
	if err := c.d.Err(); err != nil {
		return laze.Value{}, err
	}
	if !f.Ok() {
		return laze.Value{}, &Error{Code: f.Code.String(), Offset: int64(f.Offset)}
	}
	return laze.Value{Type: t, View: laze.View{Arena: a, Offset: off}}, nil
}

// MarshalAppend appends v, a valid value, to dst in the form c.Form. A value has one encoding in each
// form. On failure dst is returned as it was.
//
// A value that no message decodes to, such as one of a trusted type, fails with unrepresentable.
//
// In the map form, an entries list whose keys are not in ascending order is checked for a repeated key
// in the free space of work, 4 bytes for each entry, and work is left with the values and top it had.
// If work can't hold them, MarshalAppend fails with too_large. With a dst and a work arena that have
// held the value, it allocates nothing.
func (c *Codec) MarshalAppend(dst []byte, work *laze.Arena, v laze.Value) ([]byte, error) {
	free := (*arena.Arena)(work)
	free.Borrow()
	defer free.Return()
	start := len(dst)
	out, code := c.e.encode(v.Type, v.View, c.Form, dst, free)
	if code != 0 {
		return out[:start], &Error{code.String(), int64(len(out) - start), pointer(out[start:])}
	}
	return out, nil
}

// MarshalWrite writes v to w as MarshalAppend gives it, in pieces of about 4 KiB, which the Codec
// gathers, and long strings by themselves. On failure, what it wrote is the start of the message, which
// the caller discards. An error of w is returned as it is, and nothing is written after it.
func (c *Codec) MarshalWrite(w io.Writer, work *laze.Arena, v laze.Value) error {
	free := (*arena.Arena)(work)
	code, err := c.e.Write(w, free, func(out []byte) ([]byte, codec.Code) {
		return c.e.encode(v.Type, v.View, c.Form, out, free)
	})
	if err != nil || code == 0 {
		return err
	}
	// The error's pointer is found in the message, which only a failure encodes again.
	_, err = c.MarshalAppend(nil, work, v)
	return err
}
