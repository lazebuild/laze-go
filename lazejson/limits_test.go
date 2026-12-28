package lazejson_test

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeschema"
)

// minRoom returns the least room an arena needs to decode in as ty.
func minRoom(t *testing.T, m *laze.Linked, ty uint32, in string) uint32 {
	c := newCodec(m, ty)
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
	m := fileModel(t, filepath.Join(suiteDir, "schema.json"), suiteDir, nil)
	for _, c := range []struct{ ty, escaped, plain string }{
		{"vString", `"\u0041\u0041\u0041"`, `"AAA"`},
		{"vString", `"\u0061"`, `"a"`},
		{"mStr", `{"\u0041\u0041\u0041":1}`, `{"AAA":1}`},
	} {
		ty := lookup(t, m, c.ty)
		if got, want := minRoom(t, m, ty, c.escaped), minRoom(t, m, ty, c.plain); got != want {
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
	m := fileModel(t, filepath.Join(suiteDir, "schema.json"), suiteDir, nil)
	ty := lookup(t, m, "mStr")
	key := strings.Repeat("a", arena.MaxListBytes+1)
	in := []byte(`{"` + key + `":1}`)
	_, err := newCodec(m, ty).Unmarshal(in, new(laze.Arena))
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
	const packages = 80
	var uses, fields strings.Builder
	var docs []lazeschema.Document
	parse := func(text string) lazeschema.Document {
		d, err := lazeschema.Parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for i := range packages {
		docs = append(docs, parse(fmt.Sprintf(`{"$schema":"laze:schema","$package":"example:p%d","o":{"$type":"option","of":"u32"}}`, i)))
		fmt.Fprintf(&uses, `,"p%d":"example:p%d"`, i, i)
		fmt.Fprintf(&fields, `,"f%d":"p%d.o"`, i, i)
	}
	m, err := lazeschema.Build(parse(`{"$schema":"laze:schema","$package":"example:root","$use":{`+uses.String()[1:]+`},
		"r":{"$type":"record"`+fields.String()+`},
		"v":{"$type":"variant","$json":{"tag":"t","shorthand":true},"a":"r"}}`), docs...)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ ty, in string }{
		{"r", `{}`}, {"r", `{"f79":1}`}, {"v", `"a"`}, {"v", `{"t":"a","f0":1}`},
	} {
		var a laze.Arena
		codec := newCodec(m, lookup(t, m, c.ty))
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

// Find compares keys of any length, escaped in the text or in the pointer, in one buffer.
func TestFind(t *testing.T) {
	var text strings.Builder
	text.WriteString(`{`)
	for i := range 100 {
		fmt.Fprintf(&text, `"%s%d~/\u00e9":[0,{"b":%d}],`, strings.Repeat("k", 100), i, i)
	}
	text.WriteString(`"z":[]}`)
	in := []byte(text.String())
	for i := range 100 {
		at, ok := lazejson.Find(in, fmt.Sprintf("/%s%d~0~1é/1/b", strings.Repeat("k", 100), i))
		if want := fmt.Sprintf("%d}]", i); !ok || !strings.HasPrefix(text.String()[at:], want) {
			t.Fatalf("key %d: %d, %v", i, at, ok)
		}
	}
	if _, ok := lazejson.Find(in, "/k"); ok {
		t.Error("it finds a key that is not there")
	}
	if n := testing.AllocsPerRun(5, func() { lazejson.Find(in, "/z") }); n >= 100 {
		t.Errorf("%v allocations for 100 keys", n)
	}
}
