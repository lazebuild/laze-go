package lazejson_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// TestCost checks what each case of the suite pays. The text and the regions of the value have n bytes together. A
// decode of the compact text and an encode pay for n, and a copy for the regions. An operation with a step less than it
// takes fails with ErrCostLimit, also one that fails otherwise.
func TestCost(t *testing.T) {
	block, other := make([]byte, 1<<20), make([]byte, 1<<20)
	const plenty = 1 << 24
	// A record that is not short, whose first field is a box of nothing.
	short := resolveModel(t, []byte(`{"$schema":"laze:schema","$package":"example:case","v":{"$type":"variant","$json":{"tag":"t","shorthand":true},"a":"r"},
		"r":{"$type":"record","x":{"$type":"box","of":{"$type":"option","of":"f64"}},"y":{"$type":"option","of":"u32"}}}`), lazetest.NoDocuments)
	cases := append(loadSuite(t), &suiteCase{Type: "v", in: []byte(`{"t":"a","y":1}`), Output: `{"t":"a","y":1}`, m: short},
		&suiteCase{Type: "v", in: []byte(`"a"`), Output: `"a"`, m: short})
	for _, c := range cases {
		if c.in == nil || c.Type == "big" {
			continue
		}
		// decode returns the value of text, and the steps that it takes.
		decode := func(ty uint32, text string) (laze.Value, uint64, error) {
			a := laze.NewArena(block, plenty)
			v, err := newCodec(c.m, ty).Decode([]byte(text), a)
			took := plenty - a.Steps()
			if took > 0 {
				b := laze.NewArena(other, took-1)
				if _, err := newCodec(c.m, ty).Decode([]byte(text), b); err != laze.ErrCostLimit || b.Steps() != 0 || b.Len() != laze.Reserved {
					t.Errorf("%s with %d of %d steps: %v, with %d left and %d bytes of values", c, took-1, took, err, b.Steps(), b.Len())
				}
			}
			return v, took, err
		}
		ty := lookup(t, c.m, c.Type)
		if _, _, err := decode(ty, string(c.in)); err != nil || c.Error != nil {
			continue
		}
		if c.EncodeAs != "" {
			ty = lookup(t, c.m, c.EncodeAs)
		}
		v, took, err := decode(ty, c.Output)
		if err != nil {
			t.Fatalf("%s: %v", c, err)
		}
		// A space more of text is a byte more. The first that takes another step gives the exact count.
		n := 8*took + 1
		for text := c.Output + " "; ; text += " " {
			n--
			if _, more, _ := decode(ty, text); more > took {
				break
			}
		}
		v, _, _ = decode(ty, c.Output)
		a := laze.NewArena(other, plenty)
		if err := lazejson.Marshal(io.Discard, a, v); err != nil || a.Steps() != plenty-took {
			t.Errorf("%s: %v, an encode takes %d steps and a decode %d", c, err, plenty-a.Steps(), took)
		}
		if err := lazejson.Marshal(io.Discard, laze.NewArena(other, took-1), v); err != laze.ErrCostLimit {
			t.Errorf("%s: %v from an encode with a step less than it takes", c, err)
		}
		a.Reset()
		if v.Arg.Arena != nil {
			_, err = v.Type.Copy(a, v.Arg)
		}
		if err != nil || plenty-a.Steps() != (n-uint64(len(c.Output))+7)/8 {
			t.Errorf("%s: %v, a copy takes %d steps for %d bytes", c, err, plenty-a.Steps(), n-uint64(len(c.Output)))
		}
	}
}

// TestCostStops checks that the steps bound the work and not only the result. A decode reads no more than a window of
// text that it can't pay for, and an encode gives no piece that it didn't pay for.
func TestCostStops(t *testing.T) {
	const steps = 1 << 14
	m := resolveModel(t, []byte(recordsSchema), lazetest.NoDocuments)
	for _, c := range []struct{ start, item string }{{"[", " "}, {`[""`, `,""`}, {`["`, "x"}} {
		a := laze.NewArena(make([]byte, 1<<20), steps)
		var d lazejson.Decoder
		d.Reset(a, typ(m, lookup(t, m, "strings")))
		_, err := d.Write([]byte(c.start))
		read, piece := 0, []byte(strings.Repeat(c.item, 1<<10))
		for ; err == nil && read < 1<<20; read += len(piece) {
			_, err = d.Write(piece)
		}
		if err != laze.ErrCostLimit || read > 8*steps+16<<10+len(piece) || a.Len() != laze.Reserved {
			t.Errorf("%s: %v after %d bytes, with %d bytes of values", c.start+c.item, err, read, a.Len())
		}
	}
	v := lazetest.Must(newCodec(m, lookup(t, m, "rows")).Decode([]byte(records(200)), lazetest.Arena()))
	// encode returns the steps that are taken after each piece that an encode with n steps gives.
	encode := func(n uint64) (took []uint64, err error) {
		a := laze.NewArena(make([]byte, 1<<20), n)
		var e lazejson.Encoder
		piece := make([]byte, 4<<10)
		for e.Reset(a, v); ; took = append(took, n-a.Steps()) {
			if _, err = e.Read(piece); err != nil {
				return took, err
			}
		}
	}
	took, err := encode(1 << 24)
	if err != io.EOF || len(took) < 4 {
		t.Fatalf("%v after %d pieces", err, len(took))
	}
	for k, n := range took {
		with, _ := encode(n)
		less, err := encode(n - 1)
		if len(with) < k+1 || len(less) != k || err != laze.ErrCostLimit {
			t.Errorf("piece %d comes with %d and %d pieces for %d steps and one less, %v", k, len(with), len(less), n, err)
		}
	}
}

type suiteRun struct {
	t     *testing.T
	m     *laze.Linked
	block []byte // for the decodes that read in parts
	at    int64  // the offset of the error of the last decode
	small [768]byte
}

// failure is err's code, and the pointer of its offset in text.
func failure(err error, text []byte) string {
	e := err.(*lazejson.Error)
	return e.Code + " " + lazejson.Pointer(text, int(e.Offset))
}

// decode decodes in as ty into a, checking that a decoded value is valid, a failed decode leaves the
// arena's values as they were, and one that gets the text in parts does the same for the same steps.
func (r *suiteRun) decode(ty uint32, in []byte, a *laze.Arena) (laze.Arg, string) {
	c := newCodec(r.m, ty)
	before, steps := bytes.Clone(a.Bytes()), a.Steps()
	v, err := c.Decode(in, a)
	code, off := codeAt(err)
	r.at = off
	size := len((*arena.Arena)(a).Buf())
	if len(r.block) < size {
		r.block = make([]byte, size)
	}
	for i, cut := range cuts(in) {
		b := laze.NewArena(r.block[:size], steps)
		lazetest.Must(b.NewBytes(before[laze.Reserved:]))
		w, rerr := cut(b, c.t)
		if rcode, roff := codeAt(rerr); rcode != code || roff != off || w.Arg.Bits != v.Arg.Bits || !bytes.Equal(b.Bytes(), a.Bytes()) || b.Steps() != a.Steps() {
			return laze.Arg{}, fmt.Sprintf("cut %d: %v, not %v, with %d steps left, not %d", i, rerr, err, b.Steps(), a.Steps())
		}
	}
	if err != nil {
		if !bytes.Equal(a.Bytes(), before) {
			return laze.Arg{}, "arena changed by failed decode: " + err.Error()
		}
		return laze.Arg{}, failure(err, in)
	}
	if v.Type != typ(r.m, ty) {
		return laze.Arg{}, "decoded value's type isn't the codec's"
	}
	if err := laze.Validate(lazetest.Arena(), v); err != nil {
		return laze.Arg{}, "invalid value: " + err.Error()
	}
	return v.Arg, ""
}

// encode encodes a value a byte at a time, checking that it adds nothing to the arena that it works in, that each read
// has a byte, that a Marshal in a small arena gives the same text for the same steps, and that on failure the text is
// that up to the offset of the error.
func (r *suiteRun) encode(ty uint32, x laze.Arg) string {
	v := laze.Value{Type: typ(r.m, ty), Arg: x}
	a := lazetest.Arena()
	lazetest.Must(a.NewString("prefix"))
	n := a.Len()
	var out, small bytes.Buffer
	var e lazejson.Encoder
	e.Reset(a, v)
	var piece [1]byte
	k, err := e.Read(piece[:])
	for ; err == nil; k, err = e.Read(piece[:]) {
		if k == 0 {
			return "an empty read"
		}
		out.Write(piece[:k])
	}
	if err == io.EOF {
		err = nil
	}
	if a.Len() != n {
		return "arena changed by an encode"
	}
	code, at := codeAt(err)
	less := laze.NewArena(r.small[:], 1<<24)
	if serr := lazejson.Marshal(&small, less, v); !errors.Is(serr, laze.ErrTooLarge) {
		if scode, sat := codeAt(serr); scode != code || sat != at || !bytes.Equal(small.Bytes(), out.Bytes()) || less.Steps() != a.Steps() {
			return fmt.Sprintf("in small pieces: %s, %v, not %v, with %d steps left, not %d", &small, serr, err, less.Steps(), a.Steps())
		}
	}
	if _, err := less.New(uint32(len(r.small))-less.Len(), 1); err != nil {
		return "an encode keeps some of the arena"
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
		v, err := typ(c.m, ty).Open(lazetest.Arena(), laze.View{Arena: laze.OpenArena(mem), Offset: *c.Root})
		if c.Invalid != nil {
			if e, ok := err.(*laze.ValidateError); !ok || *e != (laze.ValidateError{Code: c.Invalid.Code, Offset: c.Invalid.Off}) {
				return fmt.Sprintf("validate: got %v, want %v", err, c.Invalid)
			}
			return ""
		}
		if err != nil {
			return "invalid value: " + err.Error()
		}
		if got := r.encode(ty, v.Arg); got != c.want() {
			return fmt.Sprintf("got %q, want %q", got, c.want())
		}
		return r.reencodes(ty, c.want())
	}
	a := lazetest.Arena()
	if c.Type == "big" {
		// Its items are 128 MiB.
		a = laze.NewArena(make([]byte, 1<<28+1<<20), 1<<24)
	}
	x, fail := r.decode(ty, c.in, a)
	got := fail
	switch {
	case fail != "" && c.EncodeAs != "":
		return "decode: " + fail
	case fail == "":
		got = r.encode(to, x)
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
	x, fail := r.decode(ty, c.in, a)
	switch {
	case fail != "":
		return "decode after arenaBefore: " + fail
	case !bytes.Equal(a.Bytes(), unhex(r.t, c.Arena)) || x != typ(r.m, ty).At(laze.View{Arena: a, Offset: *c.Root}).Arg:
		return fmt.Sprintf("arena %x value %x", a.Bytes(), x.Bits)
	}
	if got := r.encode(ty, x); got != c.want() {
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
	x, fail := r.decode(ty, []byte(out), a)
	if fail == "" {
		fail = r.encode(ty, x)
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
	// Each input decodes in the same two arenas.
	a, b := lazetest.Arena(), lazetest.Arena()
	f.Fuzz(func(t *testing.T, i uint16, in []byte) {
		cc := codecs[int(i)%len(cases)]
		a.Reset()
		v, err := cc.Decode(in, a)
		code, off := codeAt(err)
		for i, cut := range cuts(in) {
			b.Reset()
			_, rerr := cut(b, cc.t)
			if rcode, roff := codeAt(rerr); rcode != code || roff != off {
				t.Fatalf("cut %d: %v, not %v", i, rerr, err)
			}
		}
		if err != nil {
			lazejson.Pointer(in, int(off))
			return
		}
		b.Reset()
		if err := laze.Validate(b, v); err != nil {
			t.Fatal(err)
		}
		out, err := cc.Marshal(v)
		if err != nil {
			return
		}
		b.Reset()
		w, err := cc.Decode(out, b)
		if err != nil {
			t.Fatalf("%s decodes as %s", out, err)
		}
		if again, _ := cc.Marshal(w); string(again) != string(out) {
			t.Fatalf("%s encodes as %s", out, again)
		}
	})
}
