package lazejson_test

import (
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeschema"
)

// minRoom returns the least room an arena needs to decode in as ty.
func minRoom(t *testing.T, m *laze.Linked, ty uint32, in string) uint32 {
	c := newCodec(m, ty)
	for room := range uint32(1024) {
		a := laze.NewArena(make([]byte, laze.Reserved+room), 0)
		if _, err := c.Unmarshal([]byte(in), a); err == nil {
			return room
		} else if code, _ := codeAt(err); code != "too_large" || !errors.Is(err, laze.ErrTooLarge) {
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
	escaped, plain := strings.Repeat(`\u0041`, 100), strings.Repeat("A", 100)
	for _, c := range []struct{ ty, text string }{{"vString", `"%s"`}, {"mStr", `{"%s":1}`}} {
		ty := lookup(t, m, c.ty)
		got, want := minRoom(t, m, ty, fmt.Sprintf(c.text, escaped)), minRoom(t, m, ty, fmt.Sprintf(c.text, plain))
		if got != want {
			t.Errorf("%s: room %d escaped, want %d", c.ty, got, want)
		}
	}
}

// TestTagRoom checks what a decode doesn't hold: the spaces around the colon of a tag that is first, and a tag's
// value of a wrong type.
func TestTagRoom(t *testing.T) {
	m := fileModel(t, filepath.Join(suiteDir, "schema.json"), suiteDir, nil)
	c := newCodec(m, lookup(t, m, "tv"))
	long := strings.Repeat(" ", 1<<20)
	for _, x := range []struct {
		in, code string
		at       int64
	}{
		{`{"kind"` + long + `:` + long + `"b"}`, "", 0},
		{`{"kind":[` + long + `]}`, "wrong_type", 8},
		{`{"x":1,"kind":[` + long + `]}`, "wrong_type", 14},
	} {
		_, err := c.Unmarshal([]byte(x.in), laze.NewArena(make([]byte, 1<<10), 0))
		if code, at := codeAt(err); code != x.code || at != x.at {
			t.Errorf("%.15s: %v, want %q at %d", x.in, err, x.code, x.at)
		}
	}
}

// TestLongNumber checks that a number has at most 16 KiB, also in a look ahead for a tag, which has more of the text.
// The numbers are of a wrong type, which is the error of one that fits.
func TestLongNumber(t *testing.T) {
	m := fileModel(t, filepath.Join(suiteDir, "schema.json"), suiteDir, nil)
	c := newCodec(m, lookup(t, m, "tv"))
	for n, want := range map[int]string{16 << 10: "wrong_type", 16<<10 + 1: "too_large", 40 << 10: "too_large"} {
		number := "1." + strings.Repeat("0", n-2)
		for _, start := range []string{`{"kind":"a","x":`, `{"x":`} {
			_, err := c.Unmarshal([]byte(start+number+`,"kind":"a"}`), lazetest.Arena())
			if code, at := codeAt(err); code != want || at != int64(len(start)) {
				t.Errorf("%s and a number of %d bytes: %v, want %s", start, n, err, want)
			}
		}
	}
}

// TestLongZeros checks that a number ends after a leading zero, however many follow it.
func TestLongZeros(t *testing.T) {
	m := resolveModel(t, []byte(`{"$schema":"laze:schema","$package":"example:case","ns":{"$type":"list","of":"f64"}}`), lazetest.NoDocuments)
	c := newCodec(m, lookup(t, m, "ns"))
	for _, n := range []int{2, 16 << 10, 40 << 10} {
		_, err := c.Unmarshal([]byte("["+strings.Repeat("0", n)+"]"), lazetest.Arena())
		if code, at := codeAt(err); code != "syntax" || at != 2 {
			t.Errorf("%d zeros: %v, want syntax at 2", n, err)
		}
	}
}

// TestDeepWithoutRoom checks that an encode without room for a level has written the text up to its error.
func TestDeepWithoutRoom(t *testing.T) {
	m := fileModel(t, filepath.Join(suiteDir, "schema.json"), suiteDir, nil)
	const depth = 60
	text := strings.Repeat("[", depth) + strings.Repeat("]", depth)
	v := lazetest.Must(newCodec(m, lookup(t, m, "dList")).Unmarshal([]byte(text), lazetest.Arena()))
	for size := 300; size < 36*depth; size += 100 {
		var out strings.Builder
		err := lazejson.Marshal(&out, laze.NewArena(make([]byte, size), 0), v)
		if code, at := codeAt(err); code != "too_large" || at != int64(out.Len()) {
			t.Errorf("in %d bytes: %v after %d bytes", size, err, out.Len())
		}
	}
}

// endless reads the same byte without end.
type endless byte

func (e endless) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = byte(e)
	}
	return len(b), nil
}

// TestLongTexts checks what is too long whatever the arena has room for: a key over arena.MaxListBytes, at the
// key, and a text of more than 2^32 - 1 bytes, at that offset. One byte less is read to its end.
func TestLongTexts(t *testing.T) {
	if testing.Short() {
		t.Skip("decodes a 256 MiB key and two texts of 4 GiB")
	}
	m := fileModel(t, filepath.Join(suiteDir, "schema.json"), suiteDir, nil)
	a := laze.NewArena(make([]byte, arena.MaxListBytes+1<<20), 0)
	c := newCodec(m, lookup(t, m, "mStr"))
	for _, x := range []struct {
		start string
		fill  byte
		size  int64
		code  string
		at    int64
	}{
		{` {"`, 'a', 1 << 30, "too_large", 2},
		{`{`, ' ', math.MaxUint32 + 1, "too_large", math.MaxUint32},
		{`{`, ' ', math.MaxUint32, "syntax", math.MaxUint32},
	} {
		_, err := lazejson.Unmarshal(a, laze.Value{Type: c.t}, io.LimitReader(io.MultiReader(strings.NewReader(x.start), endless(x.fill)), x.size))
		if code, at := codeAt(err); code != x.code || at != x.at {
			t.Errorf("%s and %d bytes in all: %v, want %s at %d", x.start, x.size, err, x.code, x.at)
		}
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
		a := lazetest.Arena()
		codec := newCodec(m, lookup(t, m, c.ty))
		v, err := codec.Unmarshal([]byte(c.in), a)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if out, err := codec.Marshal(v); err != nil || string(out) != c.in {
			t.Errorf("%s: encoded as %s, %v", c.in, out, err)
		}
	}
}
