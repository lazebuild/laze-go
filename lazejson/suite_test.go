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

	"laze.build/laze"
	"laze.build/laze/internal/arena"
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

type suiteError struct {
	Code, Pointer string
	Offset        *int64
}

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
	t     *testing.T
	m     *laze.Linked
	block []byte // for the decodes that read in parts
	at    int64  // the offset of the error of the last decode
	small [600]byte
}

// failure is err's code, and the pointer of its offset in text.
func failure(err error, text []byte) string {
	e := err.(*lazejson.Error)
	return e.Code + " " + lazejson.Pointer(text, int(e.Offset))
}

// decode decodes in as ty into a, checking that a decoded value is valid, a failed decode leaves the
// arena as it was, and one from a reader that gives the text in parts does the same.
func (r *suiteRun) decode(ty uint32, in []byte, a *laze.Arena) (uint32, string) {
	c := newCodec(r.m, ty)
	before := bytes.Clone(a.Bytes())
	v, err := c.Unmarshal(in, a)
	code, off := codeAt(err)
	r.at = off
	size := len((*arena.Arena)(a).Buf())
	if len(r.block) < size {
		r.block = make([]byte, size)
	}
	for i, part := range readers(in) {
		b := laze.NewArena(r.block[:size], 0)
		lazetest.Must(b.NewBytes(before[laze.Reserved:]))
		w, rerr := lazejson.Unmarshal(b, laze.Value{Type: c.t}, part)
		if rcode, roff := codeAt(rerr); rcode != code || roff != off || w.View.Offset != v.View.Offset || !bytes.Equal(b.Bytes(), a.Bytes()) {
			return 0, fmt.Sprintf("reader %d: %v, not %v", i, rerr, err)
		}
	}
	if err != nil {
		if !bytes.Equal(a.Bytes(), before) {
			return 0, "arena changed by failed decode: " + err.Error()
		}
		return 0, failure(err, in)
	}
	if v.Type != typ(r.m, ty) {
		return 0, "decoded value's type isn't the codec's"
	}
	if err := laze.Validate(lazetest.Arena(), v); err != nil {
		return 0, "invalid value: " + err.Error()
	}
	return v.View.Offset, ""
}

// refusing is a sink that takes n writes, and refuses the next.
type refusing struct {
	bytes.Buffer
	n int
}

var errRefused = errors.New("refused")

func (r *refusing) Write(b []byte) (int, error) {
	if r.n--; r.n < 0 {
		return 0, errRefused
	}
	return r.Buffer.Write(b)
}

// encode encodes a value, checking that it adds nothing to the arena that it works in, writes the same text in
// smaller pieces, on failure has written the text up to the offset of the error, and fails with the refusal of each
// write.
func (r *suiteRun) encode(ty uint32, mem []byte, off uint32) string {
	v := laze.Value{Type: typ(r.m, ty), View: laze.View{Arena: laze.OpenArena(mem), Offset: off}}
	a := lazetest.Arena()
	lazetest.Must(a.NewString("prefix"))
	n := a.Len()
	var out, small bytes.Buffer
	err := lazejson.Marshal(&out, a, v)
	for i := 0; ; i++ {
		sink := refusing{n: i}
		rerr := lazejson.Marshal(&sink, a, v)
		if sink.n >= 0 {
			break
		}
		if rerr != errRefused || !bytes.HasPrefix(out.Bytes(), sink.Bytes()) {
			return fmt.Sprintf("write %d refused: %v after %q", i, rerr, &sink)
		}
	}
	if a.Len() != n {
		return "arena changed by an encode"
	}
	code, at := codeAt(err)
	if serr := lazejson.Marshal(&small, laze.NewArena(r.small[:], 0), v); !errors.Is(serr, laze.ErrTooLarge) {
		if scode, sat := codeAt(serr); scode != code || sat != at || !bytes.Equal(small.Bytes(), out.Bytes()) {
			return fmt.Sprintf("in small pieces: %s, %v, not %v", &small, serr, err)
		}
	}
	if err != nil {
		if at != int64(out.Len()) {
			return fmt.Sprintf("%v after %d bytes", err, out.Len())
		}
		return failure(err, out.Bytes())
	}
	return "ok " + out.String()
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
		err := laze.Validate(lazetest.Arena(), laze.Value{Type: typ(c.m, ty), View: laze.View{Arena: laze.OpenArena(mem), Offset: *c.Root}})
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
	a := lazetest.Arena()
	if c.Type == "big" {
		// Its items are 128 MiB.
		a = laze.NewArena(make([]byte, 1<<28+1<<20), 0)
	}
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
	if c.Error != nil && c.Error.Offset != nil && r.at != *c.Error.Offset {
		return fmt.Sprintf("%s at byte %d, want byte %d", got, r.at, *c.Error.Offset)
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
	if c.Error != nil && (c.Error.Code == "syntax" || c.Error.Code == "too_large") || len(c.in) > 1000 {
		return ""
	}
	return r.prefixes(ty, c.in, a)
}

// layout checks that decoding into an arena holding arenaBefore gives exactly arena and root,
// which encodes as the case wants.
func (r *suiteRun) layout(c *suiteCase, ty uint32) string {
	a := lazetest.Arena()
	if c.ArenaBefore != "" {
		lazetest.Must(a.NewBytes(unhex(r.t, c.ArenaBefore)[laze.Reserved:]))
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
	a := lazetest.Arena()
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
// valid, and its encoding decodes and encodes to itself. How the text is cut changes nothing.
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
		v, err := cc.Unmarshal(in, lazetest.Arena())
		code, off := codeAt(err)
		for i, part := range readers(in) {
			_, rerr := lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: cc.t}, part)
			if rcode, roff := codeAt(rerr); rcode != code || roff != off {
				t.Fatalf("reader %d: %v, not %v", i, rerr, err)
			}
		}
		if err != nil {
			lazejson.Pointer(in, int(off))
			return
		}
		if err := laze.Validate(lazetest.Arena(), v); err != nil {
			t.Fatal(err)
		}
		out, err := cc.Marshal(v)
		if err != nil {
			return
		}
		w, err := cc.Unmarshal(out, lazetest.Arena())
		if err != nil {
			t.Fatalf("%s decodes as %s", out, err)
		}
		if again, _ := cc.Marshal(w); string(again) != string(out) {
			t.Fatalf("%s encodes as %s", out, again)
		}
	})
}
