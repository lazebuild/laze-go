package lazejson_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"laze.build/laze"
	"laze.build/laze/lazejson"

	"laze.build/laze/internal/lazetest"
)

const suiteDir = "../.laze/conformance/json"

// resolveModel builds the package of schema document data, loading the packages it uses through
// load, which must succeed. typ and newCodec read it.
func resolveModel(t testing.TB, data []byte, load func(name string) ([]byte, error)) *laze.Linked {
	root, err := lazetest.Build(string(data), load)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// fileModel builds the package of the schema document at path, with the packages it uses read
// from the files of dir that imports names.
func fileModel(t testing.TB, path, dir string, imports map[string]string) *laze.Linked {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolveModel(t, data, func(name string) ([]byte, error) {
		f, ok := imports[name]
		if !ok {
			return nil, os.ErrNotExist
		}
		return os.ReadFile(filepath.Join(dir, f))
	})
}

type suiteError struct{ Code, Pointer string }

type suiteCase struct {
	Type, Input, InputHex, Output, EncodeAs, Arena, ArenaBefore string
	Error                                                       *suiteError
	Root                                                        *uint32
	Invalid                                                     *struct {
		Code string
		Off  uint32
	}

	file  string
	index int
	in    []byte // nil when the value is given as bytes
	m     *laze.Linked
}

func (c *suiteCase) String() string { return fmt.Sprintf("%s %d %s", c.file, c.index, c.Type) }

func (c *suiteCase) want() string {
	if c.Error != nil {
		return c.Error.Code + " " + c.Error.Pointer
	}
	return "ok " + c.Output
}

func unhex(t testing.TB, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// loadSuite reads every case file of conformance/json, with their schemas' models.
func loadSuite(t testing.TB) []*suiteCase {
	if _, err := os.Stat(suiteDir); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(suiteDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(paths)
	models := map[string]*laze.Linked{}
	var cases []*suiteCase
	for _, p := range paths {
		if filepath.Base(p) == "schema.json" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Schema  string
			Imports map[string]string
			Cases   []*suiteCase
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		m, ok := models[doc.Schema]
		if !ok {
			m = fileModel(t, filepath.Join(suiteDir, doc.Schema), suiteDir, doc.Imports)
			models[doc.Schema] = m
		}
		for i, c := range doc.Cases {
			c.file, c.index, c.m = filepath.Base(p), i, m
			switch {
			case c.InputHex != "":
				c.in = unhex(t, c.InputHex)
			case c.Arena == "" || c.Root == nil || c.Input != "":
				c.in = []byte(c.Input)
			}
			cases = append(cases, c)
		}
	}
	return cases
}

type suiteRun struct {
	t *testing.T
	m *laze.Linked
}

// failure is e's code and pointer, after checking its offset gives the same pointer in text.
func failure(e *lazejson.Error, text []byte) string {
	if p := lazejson.PointerAt(text, uint32(e.Offset)); p != e.Pointer {
		return fmt.Sprintf("pointer %q, offset %d gives %q", e.Pointer, e.Offset, p)
	}
	return e.Code + " " + e.Pointer
}

// decode decodes in as ty into a by Unmarshal, checking that a decoded value is valid, a failed
// decode leaves the arena as it was, and UnmarshalRead does the same a byte at a time.
func (r *suiteRun) decode(ty uint32, in []byte, a *laze.Arena) (uint32, string) {
	c := newCodec(r.m, ty)
	before := bytes.Clone(a.Bytes())
	b := laze.MakeArena(slices.Clone(before), laze.MaxSize)
	v, err := c.Unmarshal(in, a)
	read, rerr := c.UnmarshalRead(iotest.OneByteReader(bytes.NewReader(in)), &b)
	code, off := codeAt(err)
	if rcode, roff := codeAt(rerr); rcode != code || roff != off || read.View.Offset != v.View.Offset || !bytes.Equal(b.Bytes(), a.Bytes()) {
		return 0, fmt.Sprintf("read a byte at a time: %v, not %v", rerr, err)
	}
	if err != nil {
		if !bytes.Equal(a.Bytes(), before) {
			return 0, "arena changed by failed decode: " + err.Error()
		}
		return 0, failure(err.(*lazejson.Error), in)
	}
	if v.Type != typ(r.m, ty) {
		return 0, "decoded value's type isn't the codec's"
	}
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, v); err != nil {
		return 0, "invalid value: " + err.Error()
	}
	return v.View.Offset, ""
}

// errGone is the error of a writer that refuses its writes.
var errGone = errors.New("the reader is gone")

// refusing is a writer that counts its writes, and refuses each.
type refusing int

func (w *refusing) Write([]byte) (int, error) {
	*w++
	return 0, errGone
}

// encode encodes by MarshalAppend into an output already holding bytes, checking that a failed
// encode leaves it as it was, that Marshal and MarshalWrite encode alike, and that a writer's error
// ends the writes.
func (r *suiteRun) encode(ty uint32, mem []byte, off uint32) string {
	c := newCodec(r.m, ty)
	a := laze.MakeArena(mem, uint32(len(mem)))
	v := laze.Value{Type: typ(r.m, ty), View: laze.View{Arena: &a, Offset: off}}
	out, err := c.MarshalAppend([]byte("prefix"), v)
	m, merr := c.Marshal(v)
	if fmt.Sprint(merr) != fmt.Sprint(err) {
		return fmt.Sprintf("Marshal: %v, MarshalAppend: %v", merr, err)
	}
	var w bytes.Buffer
	werr := c.MarshalWrite(&w, v)
	code, at := codeAt(err)
	if wcode, wat := codeAt(werr); wcode != code || wat != at || err == nil && w.String() != string(m) {
		return fmt.Sprintf("MarshalWrite: %v %s, MarshalAppend: %v %s", werr, &w, err, m)
	}
	var refuse refusing
	if werr := c.MarshalWrite(&refuse, v); err == nil && (werr != errGone || refuse != 1) {
		return fmt.Sprintf("a refusing writer: %v after %d writes", werr, refuse)
	}
	if err != nil {
		if string(out) != "prefix" {
			return "output changed by failed encode"
		}
		e := err.(*lazejson.Error)
		return e.Code + " " + e.Pointer
	}
	if string(m) != string(out[len("prefix"):]) {
		return fmt.Sprintf("Marshal %s, MarshalAppend %s", m, out)
	}
	return "ok " + string(m)
}

// run returns the failure, if any, of one case.
func (r *suiteRun) run(c *suiteCase) string {
	r.m = c.m
	ty := lookup(r.t, c.m, c.Type)
	to := ty
	if c.EncodeAs != "" {
		to = lookup(r.t, c.m, c.EncodeAs)
	}
	if c.in == nil {
		mem := unhex(r.t, c.Arena)
		a := laze.MakeArena(mem, uint32(len(mem)))
		_, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, laze.Value{Type: typ(c.m, ty), View: laze.View{Arena: &a, Offset: *c.Root}})
		if c.Invalid != nil {
			if e, ok := err.(*laze.ValidateError); !ok || *e != (laze.ValidateError{Code: c.Invalid.Code, Offset: c.Invalid.Off}) {
				return fmt.Sprintf("validate: got %v, want %v", err, c.Invalid)
			}
			return ""
		}
		if err != nil {
			return "invalid value: " + err.Error()
		}
		if got := r.encode(ty, mem, *c.Root); got != c.want() {
			return fmt.Sprintf("got %q, want %q", got, c.want())
		}
		return r.reencodes(ty, c.want())
	}
	a := new(laze.Arena)
	off, fail := r.decode(ty, c.in, a)
	got := fail
	switch {
	case fail != "" && c.EncodeAs != "":
		return "decode: " + fail
	case fail == "":
		got = r.encode(to, a.Bytes(), off)
	}
	if got != c.want() {
		return fmt.Sprintf("got %q, want %q", got, c.want())
	}
	if c.Arena != "" {
		if f := r.layout(c, ty); f != "" {
			return f
		}
	}
	if c.EncodeAs == "" {
		if f := r.reencodes(ty, got); f != "" {
			return f
		}
	}
	if c.Error != nil && (c.Error.Code == "syntax" || c.Error.Code == "too_large") {
		return ""
	}
	return r.prefixes(ty, c.in, a)
}

// layout checks that decoding into an arena holding arenaBefore gives exactly arena and root,
// which encodes as the case wants.
func (r *suiteRun) layout(c *suiteCase, ty uint32) string {
	a := new(laze.Arena)
	if c.ArenaBefore != "" {
		b := laze.MakeArena(unhex(r.t, c.ArenaBefore), laze.MaxSize)
		a = &b
	}
	off, fail := r.decode(ty, c.in, a)
	switch {
	case fail != "":
		return "decode after arenaBefore: " + fail
	case !bytes.Equal(a.Bytes(), unhex(r.t, c.Arena)) || off != *c.Root:
		return fmt.Sprintf("arena %x root %d", a.Bytes(), off)
	}
	if got := r.encode(ty, a.Bytes(), off); got != c.want() {
		return fmt.Sprintf("after arenaBefore got %q, want %q", got, c.want())
	}
	return ""
}

// reencodes checks that an output decodes as ty and encodes to itself.
func (r *suiteRun) reencodes(ty uint32, got string) string {
	out, ok := strings.CutPrefix(got, "ok ")
	if !ok {
		return ""
	}
	a := new(laze.Arena)
	off, fail := r.decode(ty, []byte(out), a)
	if fail == "" {
		fail = r.encode(ty, a.Bytes(), off)
	}
	if fail != got {
		return fmt.Sprintf("output re-encodes as %q", fail)
	}
	return ""
}

// prefixes checks that every proper prefix of a container or string fails, decoding into the
// arena that holds the case's value and leaving it as it was.
func (r *suiteRun) prefixes(ty uint32, in []byte, a *laze.Arena) string {
	trimmed := bytes.TrimRight(in, " \t\r\n")
	lead := bytes.TrimLeft(trimmed, " \t\r\n")
	if len(lead) == 0 || (lead[0] != '[' && lead[0] != '{' && lead[0] != '"') {
		return ""
	}
	for i := range len(trimmed) {
		if _, fail := r.decode(ty, in[:i], a); fail == "" {
			return fmt.Sprintf("prefix %d decodes", i)
		} else if strings.HasPrefix(fail, "arena changed") || strings.HasPrefix(fail, "invalid value") {
			return fmt.Sprintf("prefix %d: %s", i, fail)
		}
	}
	return ""
}

func TestJSONSuite(t *testing.T) {
	cases := loadSuite(t)
	r := &suiteRun{t: t}
	var fails []string
	for _, c := range cases {
		if f := r.run(c); f != "" {
			shown := "(arena)"
			if c.in != nil {
				shown = strconv.Quote(string(c.in[:min(len(c.in), 200)]))
			}
			fails = append(fails, fmt.Sprintf("%s: %s: %s", c, shown, f))
		}
	}
	if len(fails) > 0 {
		t.Fatalf("%d of %d cases fail:\n%s", len(fails), len(cases), strings.Join(fails, "\n"))
	}
	t.Logf("%d cases", len(cases))
}

// FuzzJSON decodes any input as a suite case's type. Decoding never panics, a decoded value is
// valid, and its encoding decodes and encodes to itself. Errors have pointers.
func FuzzJSON(f *testing.F) {
	cases := loadSuite(f)
	for i, c := range cases {
		if c.in != nil {
			f.Add(uint16(i), c.in)
		}
	}
	codecs := make([]codec, len(cases))
	for i, c := range cases {
		codecs[i] = newCodec(c.m, lookup(f, c.m, c.Type))
	}
	f.Fuzz(func(t *testing.T, i uint16, in []byte) {
		cc := codecs[int(i)%len(cases)]
		v, err := cc.Unmarshal(in, new(laze.Arena))
		if err != nil {
			if e := err.(*lazejson.Error); lazejson.PointerAt(in, uint32(e.Offset)) != e.Pointer {
				t.Fatalf("%v: offset gives another pointer", e)
			}
			return
		}
		if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, v); err != nil {
			t.Fatal(err)
		}
		out, err := cc.Marshal(v)
		if err != nil {
			return
		}
		w, err := cc.Unmarshal(out, new(laze.Arena))
		if err != nil {
			t.Fatalf("%s decodes as %s", out, err)
		}
		if again, _ := cc.Marshal(w); string(again) != string(out) {
			t.Fatalf("%s encodes as %s", out, again)
		}
	})
}
