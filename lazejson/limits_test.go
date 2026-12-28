package lazejson_test

import (
	"bytes"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazejson"
)

// minRoom returns the least room an arena needs to decode in as ty.
func minRoom(t *testing.T, ty laze.Type, in string) uint32 {
	c := newCodec(ty)
	for room := range uint32(256) {
		a := laze.MakeArena(make([]byte, laze.Reserved, laze.Reserved+room), laze.Reserved+room)
		if _, err := c.Unmarshal([]byte(in), &a); err == nil {
			return room
		} else if code, _ := codeAt(err); code != "too_large" {
			t.Fatalf("%s: %v", in, err)
		}
	}
	t.Fatalf("%s: no room fits", in)
	return 0
}

// TestEscapedRoom checks that an escaped string needs no more arena than its unescaped text, as a
// value and as a staged map key.
func TestEscapedRoom(t *testing.T) {
	m := lazetest.ReadModel(t, "json", "schema.json", nil)
	for _, c := range []struct{ ty, escaped, plain string }{
		{"vString", `"\u0041\u0041\u0041"`, `"AAA"`},
		{"vString", `"\u0061"`, `"a"`},
		{"mStr", `{"\u0041\u0041\u0041":1}`, `{"AAA":1}`},
	} {
		ty := lazetest.Lookup(t, m, c.ty)
		if got, want := minRoom(t, ty, c.escaped), minRoom(t, ty, c.plain); got != want {
			t.Errorf("%s %s: room %d, want %d", c.ty, c.escaped, got, want)
		}
	}
}

// TestLongKey checks that a map key over arena.MaxListBytes fails too_large at the member's value, with
// the member's pointer.
func TestLongKey(t *testing.T) {
	if testing.Short() {
		t.Skip("decodes a 256 MiB key")
	}
	m := lazetest.ReadModel(t, "json", "schema.json", nil)
	ty := lazetest.Lookup(t, m, "mStr")
	key := strings.Repeat("a", arena.MaxListBytes+1)
	in := []byte(`{"` + key + `":1}`)
	_, err := newCodec(ty).Unmarshal(in, new(laze.Arena))
	e := err.(*lazejson.Error)
	if e.Code != "too_large" || e.Offset != int64(len(in))-2 {
		t.Fatalf("got %v @%d, want too_large @%d", e.Code, e.Offset, len(in)-2)
	}
	if p := e.Pointer; p != "/"+key {
		t.Fatalf("pointer of %d bytes, want /<key>", len(p))
	}
}

// TestManyImports checks a record with fields of more packages than a path through imports holds. The
// codec keeps the schemas of one field at a time.
func TestManyImports(t *testing.T) {
	m := lazetest.ManyImports(t)
	for _, c := range []struct{ ty, in string }{
		{"r", `{}`}, {"r", `{"f79":1}`}, {"v", `"a"`}, {"v", `{"t":"a","f0":1}`},
	} {
		var a laze.Arena
		codec := newCodec(lazetest.Lookup(t, m, c.ty))
		v, err := codec.Unmarshal([]byte(c.in), &a)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if out, err := codec.Marshal(v); err != nil || string(out) != c.in {
			t.Errorf("%s: encoded as %s, %v", c.in, out, err)
		}
	}
}

// TestEscapeEnd checks escapes ending an input of 2^32 - 1 bytes, where offset + width wraps.
func TestEscapeEnd(t *testing.T) {
	if testing.Short() || strconv.IntSize == 32 {
		t.Skip("maps a 4 GiB input")
	}
	n := uint32(math.MaxUint32)
	in := make([]byte, n)
	for _, c := range []struct {
		tail    string
		r       rune
		next    uint32
		errAt   uint32
		errCode string
	}{
		{`\ud800`, -1, n, 0, ""},
		{`\u`, 0, 0, n, "syntax"},
		{`\u12`, 0, 0, n - 2, "syntax"},
		{`\`, 0, 0, n, "syntax"},
	} {
		at := n - uint32(len(c.tail))
		copy(in[at:], c.tail)
		r, next, e := lazejson.Escape(in, at)
		if r != c.r || next != c.next || e.Code.String() != c.errCode || e.Offset != c.errAt {
			t.Errorf("%s: %d, %d, %v @%d", c.tail, r, next, e.Code, e.Offset)
		}
		in[at-1] = 'a'
		if q := lazejson.CloseQuote(in, at-1); q != n {
			t.Errorf("%s: closeQuote %d, want %d", c.tail, q, n)
		}
		clear(in[at:])
	}
}

// TestCodecConcurrent runs one schema on several goroutines, each with a Codec of its own.
func TestCodecConcurrent(t *testing.T) {
	c := newCodec(meta.TypeSchema)
	v, err := c.Unmarshal(schemaJSON(t), new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	want, err := c.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			c := newCodec(meta.TypeSchema)
			a := new(laze.Arena)
			var out []byte
			for range 20 {
				a.Reset()
				v, err := c.Unmarshal(schemaJSON(t), a)
				if err != nil {
					t.Error(err)
					return
				}
				if out, err = c.MarshalAppend(out[:0], v); err != nil || !bytes.Equal(out, want) {
					t.Errorf("encode: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}
