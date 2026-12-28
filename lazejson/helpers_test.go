package lazejson_test

import (
	"io"
	"os"
	"testing"

	"laze.build/laze"
	"laze.build/laze/lazejson"
)

// codec is the JSON codec of one type, as the tests call it, with working memory of its own.
type codec struct {
	t    laze.Type
	c    *lazejson.Codec
	work *laze.Arena
}

func newCodec(t laze.Type) codec { return codec{t, new(lazejson.Codec), new(laze.Arena)} }

func (c codec) Unmarshal(in []byte, a *laze.Arena) (laze.Value, error) {
	return c.c.Unmarshal(c.t, in, a)
}

func (c codec) UnmarshalRead(r io.Reader, a *laze.Arena) (laze.Value, error) {
	return c.c.UnmarshalRead(c.t, r, c.work, a)
}

func (c codec) MarshalWrite(w io.Writer, v laze.Value) error { return c.c.MarshalWrite(w, c.work, v) }

func (c codec) Marshal(v laze.Value) ([]byte, error) { return c.c.MarshalAppend(nil, c.work, v) }

func (c codec) MarshalAppend(dst []byte, v laze.Value) ([]byte, error) {
	return c.c.MarshalAppend(dst, c.work, v)
}

func schemaJSON(t testing.TB) []byte {
	b, err := os.ReadFile("../.laze/spec/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// codeAt returns err's code and offset, or "" and 0 for nil.
func codeAt(err error) (string, int64) {
	if err == nil {
		return "", 0
	}
	e := err.(*lazejson.Error)
	return e.Code, e.Offset
}

// anyDepth is how deeply a value of anySchema's any nests arrays and objects. Each is two levels of
// the 64 a value may nest, a variant and its list or map.
const anyDepth = 32
