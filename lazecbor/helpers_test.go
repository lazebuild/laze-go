package lazecbor_test

import (
	"io"

	"laze.build/laze"
	"laze.build/laze/lazecbor"
)

// forms are the forms of a message.
var forms = []struct {
	name string
	form lazecbor.Form
}{{"map", lazecbor.Map}, {"array", lazecbor.Array}}

// codec is the CBOR codec of one type, as the tests call it, with working memory of its own.
type codec struct {
	t    laze.Type
	c    *lazecbor.Codec
	work *laze.Arena
}

func newCodec(t laze.Type) codec { return codec{t, new(lazecbor.Codec), new(laze.Arena)} }

func (c codec) Unmarshal(in []byte, a *laze.Arena) (laze.Value, error) {
	return c.c.Unmarshal(c.t, in, a)
}

func (c codec) UnmarshalRead(r io.Reader, a *laze.Arena) (laze.Value, error) {
	return c.c.UnmarshalRead(c.t, r, c.work, a)
}

func (c codec) MarshalWrite(w io.Writer, v laze.Value, form lazecbor.Form) error {
	c.c.Form = form
	return c.c.MarshalWrite(w, c.work, v)
}

func (c codec) MarshalAppend(dst []byte, v laze.Value, form lazecbor.Form) ([]byte, error) {
	c.c.Form = form
	return c.c.MarshalAppend(dst, c.work, v)
}

// codeAt returns err's code and offset, or "" and 0 for nil.
func codeAt(err error) (string, int64) {
	if err == nil {
		return "", 0
	}
	e := err.(*lazecbor.Error)
	return e.Code, e.Offset
}

func second[T any](_ T, err error) error { return err }
