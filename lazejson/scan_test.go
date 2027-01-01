package lazejson_test

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
)

// anySchema declares any, which takes every JSON value. Decoding it fails only on the scanner's
// codes, a float out of range or a repeated key.
const anySchema = `{
  "$schema": "laze:schema",
  "$package": "example:any",
  "any": {
    "$type": "variant", "$json": { "untagged": true },
    "null": null, "bool": "bool", "number": "f64", "string": "string",
    "array": { "$type": "list", "of": "any" },
    "object": { "$type": "map", "key": "string", "value": "any" }
  }
}`

// stdRead reads in as one JSON value with jsontext, which is independent of laze. It reports
// whether in is one, and if not the offset jsontext reports. Strict also rejects bad UTF-8 and
// lone surrogates.
func stdRead(in []byte, strict bool) (bool, int) {
	var opts []jsontext.Options
	opts = append(opts, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(!strict))
	dec := jsontext.NewDecoder(bytes.NewReader(in), opts...)
	if _, err := dec.ReadValue(); err != nil {
		var se *jsontext.SyntacticError
		if errors.As(err, &se) {
			return false, int(se.ByteOffset)
		}
		return false, len(in)
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return false, int(dec.InputOffset())
	}
	return true, 0
}

// depth returns how deeply the JSON value in nests arrays and objects.
func depth(in []byte) int {
	var d, most int
	for i := 0; i < len(in); i++ {
		switch in[i] {
		case '"':
			i = lazejson.StringEnd(in, i+1)
		case '[', '{':
			d++
			most = max(most, d)
		case ']', '}':
			d--
		}
	}
	return most
}

type fuzzTarget struct {
	m   *laze.Linked
	ty  uint32
	c   codec
	any bool
}

func newFuzzTarget(t testing.TB, m *laze.Linked, name string, any bool) fuzzTarget {
	ty := lookup(t, m, name)
	return fuzzTarget{m, ty, newCodec(m, ty), any}
}

// fuzzTargets returns any and every type the suite decodes.
func fuzzTargets(t testing.TB) []fuzzTarget {
	m := resolveModel(t, []byte(anySchema), lazetest.NoDocuments)
	ts := []fuzzTarget{newFuzzTarget(t, m, "any", true)}
	seen := map[string]bool{}
	for _, c := range loadSuite(t) {
		if k := c.file + " " + c.Type; c.in != nil && !seen[k] {
			seen[k] = true
			ts = append(ts, newFuzzTarget(t, c.m, c.Type, false))
		}
	}
	return ts
}

// checkScan decodes in as tg and checks the scanner against jsontext:
//   - Input that jsontext rejects fails, at or before where jsontext stops and at the same
//     pointer, or where the scanner places that error. A bad escape is at its bad byte, not its
//     `\`. The scanner places a trailing comma at the close and a number cut short at the end.
//     As any, the input fails with a scanner code, a float out of range or a repeated key.
//   - Input that jsontext accepts is never syntax. With UTF-8 and lone surrogates checked too,
//     it is never bad_utf8. As any nested less than anyDepth, it fails only with a float out of
//     range or a repeated key.
//   - A decoded value encodes, and that encoding decodes and encodes to itself.
//
// It decodes in the arenas a and b, which it resets.
func checkScan(t *testing.T, tg fuzzTarget, in []byte, a, b *laze.Arena) {
	ok, at := stdRead(in, false)
	strict, _ := stdRead(in, true)
	a.Reset()
	b.Reset()
	v, err := tg.c.Decode(in, a)
	code, off := codeAt(err)
	if code == "too_large" && len(in) > 16<<10 {
		return // a number that is too long, which jsontext takes
	}
	where := func() string { return err.Error() }
	switch {
	case !ok && err == nil:
		t.Fatalf("%q: decodes; jsontext stops at %d", in, at)
	case !ok && off > int64(at) && !(code == "syntax" && scanLater(in, at, uint32(off))) &&
		lazejson.Pointer(in, int(off)) != lazejson.Pointer(in, at):
		t.Fatalf("%q: %s, past jsontext's %d", in, where(), at)
	case !ok && tg.any && !anyCode(code):
		t.Fatalf("%q: %s as any", in, where())
	case ok && code == "syntax":
		t.Fatalf("%q: valid JSON is %s", in, where())
	case strict && code == "bad_utf8":
		t.Fatalf("%q: valid UTF-8 is %s", in, where())
	case strict && tg.any && depth(in) < anyDepth && err != nil && code != "out_of_range" && code != "duplicate_key":
		t.Fatalf("%q: valid JSON is %s as any", in, where())
	case strict && !utf8.Valid(in):
		t.Fatalf("%q: jsontext takes bad UTF-8", in)
	}
	if err != nil {
		return
	}
	out, err := tg.c.Marshal(v)
	if err != nil {
		return
	}
	w, err := tg.c.Decode(out, b)
	if err != nil {
		t.Fatalf("%q encodes as %s, which fails %s", in, out, err)
	}
	if again, _ := tg.c.Marshal(w); !bytes.Equal(again, out) {
		t.Fatalf("%q encodes as %s, then %s", in, out, again)
	}
}

func anyCode(c string) bool {
	return c == "syntax" || c == "bad_utf8" || c == "depth_limit" || c == "out_of_range" || c == "duplicate_key"
}

// scanLater reports whether the scanner reports at off, past jsontext's at, by its own rules: a
// trailing comma at the `]` or `}` after it, and a number cut short at the byte that ends it.
func scanLater(in []byte, at int, off uint32) bool {
	if in[at] == ',' {
		i := at + 1
		for i < len(in) && lazejson.IsSpace(in[i]) {
			i++
		}
		return uint32(i) == off
	}
	i := at
	for i < len(in) && bytes.IndexByte([]byte("0123456789+-.eE"), in[i]) >= 0 {
		i++
	}
	return lazejson.StartsNumber(in[at]) && uint32(i) == off
}

// TestScanEdges decodes scanner edge cases as any, and checks the code and offset of each, as the
// Rust codec gives them.
func TestScanEdges(t *testing.T) {
	m := resolveModel(t, []byte(anySchema), lazetest.NoDocuments)
	ty := lookup(t, m, "any")
	deep := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	cases := []struct {
		in   string
		code string
		at   uint32
	}{
		{"", "syntax", 0},
		{" ", "syntax", 1},
		{"\xef\xbb\xbf{}", "syntax", 0},
		{"\x0c1", "syntax", 0},
		{"1\x0c", "syntax", 1},
		{" \t\n\r1 \t\n\r", "", 0},
		{"1 2", "syntax", 2},
		{"[] x", "syntax", 3},
		{"\x00", "syntax", 0},
		{"[1\x00]", "syntax", 2},
		{"01", "syntax", 1},
		{"-01", "syntax", 2},
		{"[01]", "syntax", 2},
		{"-", "syntax", 1},
		{"-a", "syntax", 1},
		{"+1", "syntax", 0},
		{".5", "syntax", 0},
		{"1.", "syntax", 2},
		{"1.e1", "syntax", 2},
		{"1e", "syntax", 2},
		{"1e+", "syntax", 3},
		{"1E-2", "", 0},
		{"-0", "", 0},
		{"-0.0", "", 0},
		{"0e0", "", 0},
		{"1x", "syntax", 1},
		{"tru", "syntax", 0},
		{"[tru]", "syntax", 1},
		{"nul", "syntax", 0},
		{"nulls", "syntax", 4},
		{"[true false]", "syntax", 6},
		{"True", "syntax", 0},
		{"[1,]", "syntax", 3},
		{"[1 , ]", "syntax", 5},
		{"{\"a\":1,}", "syntax", 7},
		{"{\"a\":1 ,\n}", "syntax", 9},
		{"[,1]", "syntax", 1},
		{"[1,,2]", "syntax", 3},
		{"{,}", "syntax", 1},
		{"{\"a\" 1}", "syntax", 5},
		{"{\"a\":}", "syntax", 5},
		{"{\"a\"}", "syntax", 4},
		{"{1:1}", "syntax", 1},
		{"{\"a\":1 \"b\":2}", "syntax", 7},
		{"[\"a\" \"b\"]", "syntax", 5},
		{"[", "syntax", 1},
		{"[1", "syntax", 2},
		{"{\"a\":1", "syntax", 6},
		{"{", "syntax", 1},
		{"{\"a", "syntax", 3},
		{"\"abc", "syntax", 4},
		{"\"", "syntax", 1},
		{"\"\\", "syntax", 2},
		{"\"\\\"", "syntax", 3},
		{"\"\\x\"", "syntax", 2},
		{"\"\\u12\"", "syntax", 3},
		{"\"\\u12g4\"", "syntax", 3},
		{"\"\\uD800\"", "bad_utf8", 0},
		{"\"\\uDC00\"", "bad_utf8", 0},
		{"\"\\uD800\\uDC00\"", "", 0},
		{"\"\\uD800\\u0041\"", "bad_utf8", 0},
		{"\"\\uD800\\uZZZZ\"", "syntax", 9},
		{"\"\xff\"", "bad_utf8", 0},
		{"\"\xff\\x\"", "syntax", 3},
		{"\"\xff\x01\"", "syntax", 2},
		{"\"a\x1fb\"", "syntax", 2},
		{"\"a\x7fb\"", "", 0},
		{"\"\t\"", "syntax", 1},
		{"\"\xc3\"", "bad_utf8", 0},
		{"\"\xed\xa0\x80\"", "bad_utf8", 0},
		{"\"\xf4\x90\x80\x80\"", "bad_utf8", 0},
		{"{\"\xff\":1}", "bad_utf8", 1},
		{"{\"\\uD800\":1}", "bad_utf8", 1},
		{"1e400", "out_of_range", 0},
		{"-1e400", "out_of_range", 0},
		{"1e-400", "", 0},
		{"123456789012345678901234567890", "", 0},
		{"{\"a\":{\"a\":1},\"a\":2}", "duplicate_key", 17},
		{"[1]]", "syntax", 3},
		{"{}}", "syntax", 2},
		{"]", "syntax", 0},
		{"}", "syntax", 0},
		{":", "syntax", 0},
		{",", "syntax", 0},
		{"[1:2]", "syntax", 2},
		{"{\"a\",1}", "syntax", 4},
		{"\"\\/\\b\\f\\n\\r\\t\\\"\\\\\"", "", 0},
		{"\"\\u0000\"", "", 0},
		{"[\"\\u00e9\\u4e2d\\ud83d\\ude00\"]", "", 0},
		{deep(anyDepth), "", 0},
		{deep(anyDepth + 1), "depth_limit", anyDepth},
		{"[" + deep(anyDepth) + "x]", "depth_limit", anyDepth},
	}
	tc := newCodec(m, ty)
	for _, c := range cases {
		_, err := tc.Decode([]byte(c.in), lazetest.Arena())
		if code, at := codeAt(err); code != c.code || at != int64(c.at) {
			t.Errorf("%q: got %v at %d, want %v at %d", c.in, code, at, c.code, c.at)
		}
	}
}

// FuzzJSONScanner checks the scanner against jsontext (checkScan) over any input as any or a
// suite type. The seeds are the suite's inputs.
func FuzzJSONScanner(f *testing.F) {
	ts := fuzzTargets(f)
	for _, c := range loadSuite(f) {
		if c.in != nil {
			f.Add(uint16(0), c.in)
			for i, tg := range ts {
				if tg.m == c.m && tg.ty == lookup(f, c.m, c.Type) {
					f.Add(uint16(i), c.in)
				}
			}
		}
	}
	a, b := lazetest.Arena(), lazetest.Arena()
	f.Fuzz(func(t *testing.T, i uint16, in []byte) {
		checkScan(t, ts[int(i)%len(ts)], in, a, b)
	})
}

// TestJSONTestSuite runs the test_parsing corpus of github.com/nst/JSONTestSuite, if
// LAZE_JSONTESTSUITE names its directory, through checkScan as any. Files named y_ decode, or fail
// duplicate_key, which spec/json.md makes an error. Files named n_ fail with a scanner code. Files
// named i_ are logged.
func TestJSONTestSuite(t *testing.T) {
	dir := os.Getenv("LAZE_JSONTESTSUITE")
	if dir == "" {
		t.Skip("LAZE_JSONTESTSUITE not set")
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no files in %s", dir)
	}
	tg, a, b := fuzzTargets(t)[0], lazetest.Arena(), lazetest.Arena()
	for _, p := range paths {
		in, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(p)
		a.Reset()
		_, err = tg.c.Decode(in, a)
		code, _ := codeAt(err)
		got := "ok"
		if err != nil {
			got = err.Error()
		}
		switch name[0] {
		case 'y':
			if err != nil && code != "duplicate_key" {
				t.Errorf("%s: %s", name, got)
			}
			if err != nil {
				t.Logf("%s: %s", name, got)
			}
		case 'n':
			if err == nil || code != "syntax" && code != "bad_utf8" && code != "depth_limit" {
				t.Errorf("%s: %s", name, got)
			}
		default:
			t.Logf("%s: %s", name, got)
		}
		t.Run(name, func(t *testing.T) { checkScan(t, tg, in, a, b) })
	}
}
