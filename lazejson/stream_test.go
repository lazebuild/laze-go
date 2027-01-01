package lazejson_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
)

// chunks reads r at most n bytes at a time.
type chunks struct {
	r io.Reader
	n int
}

func (c chunks) Read(b []byte) (int, error) { return c.r.Read(b[:min(c.n, len(b))]) }

// fed decodes in with a Decoder that is given at most n bytes of it at a time, from outside its buffer.
func fed(a *laze.Arena, t laze.Type, in []byte, n int) (laze.Value, error) {
	var d lazejson.Decoder
	d.Reset(a, t)
	for len(in) > 0 {
		k, err := d.Write(in[:min(n, len(in))])
		if err != nil {
			break
		}
		in = in[k:]
	}
	return d.Value()
}

// cuts are decodes of in that get it in other parts than a read of all of it gives: three through readers, and
// two in pieces of 1 and 3 bytes that the decoder copies.
func cuts(in []byte) []func(*laze.Arena, laze.Type) (laze.Value, error) {
	var all []func(*laze.Arena, laze.Type) (laze.Value, error)
	for _, r := range []io.Reader{
		iotest.OneByteReader(bytes.NewReader(in)),
		chunks{bytes.NewReader(in), 7},
		iotest.DataErrReader(chunks{bytes.NewReader(in), 1000}),
	} {
		all = append(all, func(a *laze.Arena, t laze.Type) (laze.Value, error) { return lazejson.Decode(a, t, r) })
	}
	for _, n := range []int{1, 3} {
		all = append(all, func(a *laze.Arena, t laze.Type) (laze.Value, error) { return fed(a, t, in, n) })
	}
	return all
}

// TestCuts decodes each input of the suite in arenas from the smallest up, and so through windows from no bytes
// up. How the text is cut changes nothing: not the value's bytes, nor the error, nor what fits. The error is
// too_large, or the one of a large arena.
func TestCuts(t *testing.T) {
	block, other := make([]byte, 1<<20), make([]byte, 1<<20)
	cases := loadSuite(t)
	any := resolveModel(t, []byte(anySchema), lazetest.NoDocuments)
	// Texts whose last token ends with them, after bytes that the window can drop.
	for _, in := range []string{" 1234", "  -12.5e+3", " 0123", ` "a\u00e9\ud83d\ude00b"`, " true", `[1, 234, "é"]`, ` {"a": 12, "é": [null]} `} {
		cases = append(cases, &suiteCase{file: in, Type: "any", in: []byte(in), m: any})
	}
	for _, c := range cases {
		if c.in == nil || c.Type == "big" {
			continue
		}
		cc := newCodec(c.m, lookup(t, c.m, c.Type))
		_, err := cc.Decode(c.in, laze.NewArena(other, 1<<24))
		want, at := codeAt(err)
		for size := laze.Reserved; size <= len(block); size += 1 + size/100 {
			a := laze.NewArena(block[:size], 1<<24)
			v, err := cc.Decode(c.in, a)
			code, off := codeAt(err)
			if code != "too_large" && (code != want || off != at) {
				t.Fatalf("%s in %d bytes: %v, want %s at %d", c, size, err, want, at)
			}
			for i, cut := range cuts(c.in) {
				b := laze.NewArena(other[:size], 1<<24)
				w, rerr := cut(b, cc.t)
				if rcode, roff := codeAt(rerr); rcode != code || roff != off || w.Arg.Bits != v.Arg.Bits || !bytes.Equal(b.Bytes(), a.Bytes()) {
					t.Fatalf("%s in %d bytes: cut %d gives %v, not %v", c, size, i, rerr, err)
				}
			}
			if code != "too_large" && size > 8*len(c.in)+100 {
				break // The window has all of the text from here on.
			}
		}
	}
}

const recordsSchema = `{"$schema":"laze:schema","$package":"example:case",
	"row":{"$type":"record","id":"u32","name":"string","email":"string","tags":{"$type":"list","of":"string"}},
	"rows":{"$type":"list","of":"row"}, "strings":{"$type":"list","of":"string"}, "counts":{"$type":"map","key":"string","value":"u32"},
	"event":{"$type":"variant","$json":{"tag":"kind"},"added":"row","other":null},"events":{"$type":"list","of":"event"},
	"f64s":{"$type":"list","of":"f64"}}`

func records(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, `,{"id":%d,"name":"User number %d","email":"user%d@example.com","tags":["a","bb","ccc"]}`, i, i, i)
	}
	return "[" + b.String()[1:] + "]"
}

// TestBounds checks the least arenas for a decode and an encode against what their docs say. Beside the value,
// an arena needs room for the parts of open lists, a window of a quarter of what is free, and little else.
func TestBounds(t *testing.T) {
	m := resolveModel(t, []byte(recordsSchema), lazetest.NoDocuments)
	block, values := make([]byte, 64<<20), make([]byte, 64<<20)
	// least returns the least arena in which run succeeds, within a 1/2000 part.
	least := func(name string, run func(a *laze.Arena) error) int {
		fits := func(n int) bool {
			err := run(laze.NewArena(block[:n], 1<<24))
			if err != nil && !errors.Is(err, laze.ErrTooLarge) {
				t.Fatalf("%s in %d bytes: %v", name, n, err)
			}
			return err == nil
		}
		lo, hi := laze.Reserved, 2*laze.Reserved
		for !fits(hi) {
			lo, hi = hi, 2*hi
		}
		for hi-lo > max(1, hi/2000) {
			if mid := (lo + hi) / 2; fits(mid) {
				hi = mid
			} else {
				lo = mid
			}
		}
		return hi
	}
	x := func(n int) string { return strings.Repeat("x", n) }
	for _, c := range []struct {
		name, ty, text string
		// decode and encode are the most bytes that the least arenas may have beside the value.
		decode, encode int
	}{
		{"10 records", "rows", records(10), 800, 700},
		{"1,000 records", "rows", records(1000), 48<<10 + 16<<10, 700},
		{"100,000 records", "rows", records(100_000), 100_000 * 32, 700},
		{"a string of 4 MiB", "strings", `["` + x(4<<20) + `"]`, 20 << 10, 700},
		{"an escaped string of 1 MiB", "strings", `["` + strings.Repeat(`\u0041`, 1<<20) + `"]`, 20 << 10, 700},
		{"spaces of 1 MiB", "strings", `[` + strings.Repeat(" ", 1<<20) + `"a"]`, 128, 700},
		{"a key of 1 MiB", "counts", `{"` + x(1<<20) + `":1}`, 20 << 10, 700},
		{"a tag before 1 MiB", "events", `[{"kind":"added","id":1,"name":"","email":"` + x(1<<20) + `","tags":[]}]`, 20 << 10, 700},
	} {
		if race && len(c.text) > 8<<20 {
			continue
		}
		ty := typ(m, lookup(t, m, c.ty))
		var in strings.Reader
		size := 0
		decode := least(c.name, func(a *laze.Arena) error {
			in.Reset(c.text)
			_, err := lazejson.Decode(a, ty, &in)
			if err == nil {
				size = int(a.Len())
			}
			return err
		})
		in.Reset(c.text)
		value := lazetest.Must(lazejson.Decode(laze.NewArena(values, 1<<24), ty, &in))
		encode := least(c.name, func(a *laze.Arena) error { return lazejson.Marshal(io.Discard, a, value) })
		t.Logf("%-32s text %8d, value %8d, decode %8d, encode %4d", c.name, len(c.text), size, decode, encode)
		if decode-size > c.decode || encode > c.encode {
			t.Errorf("%s: a value of %d bytes takes %d to decode and %d to encode", c.name, size, decode, encode)
		}
	}
}

// TestValuesBetweenSteps decodes a byte at a time and encodes a piece at a time, and adds a value to the arena before
// each. The values stay, and the text and the value are what they are without.
func TestValuesBetweenSteps(t *testing.T) {
	m := resolveModel(t, []byte(recordsSchema), lazetest.NoDocuments)
	const long = "a string that is \u00e9 cut anywhere, and moves when the caller adds values"
	for _, c := range []struct{ ty, text string }{
		{"rows", records(50)},
		{"strings", `["", "` + long + `", "\\` + long + `"]`},
		{"events", `[{"kind":"added","id":7,"name":"` + long + `","email":"","tags":["` + long + `"]},{"kind":"other"}]`},
		{"counts", `{"` + long + `":1,"\\` + long + `":2}`},
	} {
		cc := newCodec(m, lookup(t, m, c.ty))
		want := lazetest.Must(cc.Marshal(lazetest.Must(cc.Decode([]byte(c.text), lazetest.Arena()))))
		a := lazetest.Arena()
		var added []laze.String
		add := func() { added = append(added, lazetest.Must(a.NewString(fmt.Sprintf("added %d", len(added))))) }
		var d lazejson.Decoder
		d.Reset(a, cc.t)
		for i := range len(c.text) {
			add()
			if _, err := d.Write([]byte(c.text[i : i+1])); err != nil {
				t.Fatalf("%s: %v", c.ty, err)
			}
		}
		v := lazetest.Must(d.Value())
		lazetest.Check(laze.Validate(lazetest.Arena(), v))
		for _, size := range []int{7, 128, 200} {
			var e lazejson.Encoder
			e.Reset(a, v)
			var out []byte
			for piece := make([]byte, size, 2*size); ; {
				n, err := e.Read(piece)
				if err == io.EOF {
					break
				}
				lazetest.Check(err)
				out = append(out, piece[:n]...)
				clear(piece)
				add()
			}
			if string(out) != string(want) {
				t.Errorf("%s in pieces of %d: %s, want %s", c.ty, size, out, want)
			}
		}
		for i, s := range added {
			if want := fmt.Sprintf("added %d", i); s.String() != want {
				t.Fatalf("%s: a value reads %q, want %q", c.ty, s, want)
			}
		}
	}
}

// TestSteps checks a Decoder and an Encoder after their ends. Each gave back what it took of the arena, and takes
// nothing of it from a decode that started since, whose window is full of text. Each starts again as new.
func TestSteps(t *testing.T) {
	m := resolveModel(t, []byte(recordsSchema), lazetest.NoDocuments)
	ty, a, text := typ(m, lookup(t, m, "rows")), lazetest.Arena(), records(1000)
	var d, later lazejson.Decoder
	v := lazetest.Must(fed(a, ty, []byte(text), 100))
	d.Reset(a, ty)
	lazetest.Must(d.Write([]byte(text)))
	lazetest.Must(d.Value())
	var e lazejson.Encoder
	e.Reset(a, v)
	lazetest.Check(iotest.TestReader(&e, []byte(text)))
	pull := func() []byte {
		e.Reset(a, v)
		return lazetest.Must(io.ReadAll(&e))
	}
	out := pull()
	little := laze.NewArena(make([]byte, 1<<10), 1<<20)
	e.Reset(little, v)
	lazetest.Must(io.ReadAll(&e))
	if _, err := little.New(1<<10-laze.Reserved, 1); err != nil {
		t.Errorf("an encoder that ended keeps some of the arena: %v", err)
	}
	pull()
	later.Reset(a, ty)
	lazetest.Must(later.Write([]byte(text[:len(text)/2])))
	again, err := d.Value()
	if _, end := e.Read(make([]byte, 1)); err != nil || end != io.EOF || string(out) != text || cap(d.AvailableBuffer()) != 0 {
		t.Errorf("after the ends: %v, %v, %d bytes of %d", err, end, len(out), len(text))
	}
	lazetest.MustPanic(t, "Write after Value", func() { d.Write([]byte(" ")) })
	lazetest.Must(later.Write([]byte(text[len(text)/2:])))
	rest := lazetest.Must(later.Value())
	// One that ended inside a string decodes the next text.
	d.Reset(a, ty)
	lazetest.Must(d.Write([]byte(`[{"name":"ab`)))
	if _, err := d.Value(); err == nil {
		t.Error("a text that ends in a string decodes")
	}
	d.Reset(a, ty)
	lazetest.Must(d.Write([]byte(text)))
	for _, w := range []laze.Value{again, rest, lazetest.Must(d.Value())} {
		if got := lazetest.Must(lazetest.JSON(w)); got != lazetest.Must(lazetest.JSON(v)) {
			t.Errorf("a decoder gives %s", got)
		}
	}
	if string(pull()) != text {
		t.Error("an encoder that starts again gives another text")
	}
}

// failing is a reader and a writer that fails with err once it has given or taken n bytes.
type failing struct {
	n   int
	err error
}

func (f *failing) Read(b []byte) (int, error) {
	n := copy(b, records(1)[:f.n])
	f.n -= n
	return n, f.err
}

func (f *failing) Write(b []byte) (int, error) {
	n := min(f.n, len(b))
	if f.n -= n; n < len(b) {
		return n, f.err
	}
	return n, nil
}

// TestFailing checks that an error of a reader or of a writer is returned as it is, also one that comes with the
// last bytes, and that a decode then leaves the arena as it was.
func TestFailing(t *testing.T) {
	m := resolveModel(t, []byte(recordsSchema), lazetest.NoDocuments)
	ty := typ(m, lookup(t, m, "rows"))
	gone := errors.New("gone")
	a := lazetest.Arena()
	for _, c := range []struct {
		n         int
		err, want error
	}{{0, gone, gone}, {20, gone, gone}, {len(records(1)), gone, gone}, {0, nil, io.ErrNoProgress}, {20, nil, io.ErrNoProgress}} {
		if _, err := lazejson.Decode(a, ty, &failing{c.n, c.err}); err != c.want || a.Len() != laze.Reserved {
			t.Errorf("after %d bytes: %v, want %v, and the arena has %d", c.n, err, c.want, a.Len())
		}
	}
	// What comes before the error decides, if it is wrong.
	_, err := lazejson.Decode(a, ty, io.MultiReader(strings.NewReader(`[{"id":"x"`), iotest.ErrReader(gone)))
	if code, at := codeAt(err); code != "wrong_type" || at != 7 {
		t.Errorf("%v, want wrong_type at 7", err)
	}
	v := lazetest.Must(lazejson.Decode(a, ty, strings.NewReader(records(1000))))
	for _, c := range []struct {
		n         int
		err, want error
	}{{0, gone, gone}, {5000, gone, gone}, {5000, nil, io.ErrShortWrite}} {
		if err := lazejson.Marshal(&failing{c.n, c.err}, a, v); err != c.want {
			t.Errorf("a writer that fails after %d bytes: %v, want %v", c.n, err, c.want)
		}
	}
}

// TestEnded checks that the text of a decode is over at Value, also if a Write found the error, so a Write after it is
// a mistake that panics. It checks too that a Read of an encoder gives a piece of at most 4 KiB, whatever the
// length of its slice, so the steps bound what one Read writes.
func TestEnded(t *testing.T) {
	m := resolveModel(t, []byte(recordsSchema), lazetest.NoDocuments)
	ty, a := typ(m, lookup(t, m, "rows")), lazetest.Arena()
	var d lazejson.Decoder
	d.Reset(a, ty)
	if _, err := d.Write([]byte("[x")); err == nil {
		t.Fatal("a text that is wrong decodes")
	}
	if _, err := d.Value(); err == nil {
		t.Error("the end of a decode that failed gives no error")
	}
	lazetest.MustPanic(t, "a Write after Value", func() { d.Write([]byte("]")) })

	var e lazejson.Encoder
	e.Reset(a, lazetest.Must(lazejson.Decode(a, ty, strings.NewReader(records(1000)))))
	if n, err := e.Read(make([]byte, 1<<20)); err != nil || n == 0 || n > 4<<10 {
		t.Errorf("a Read into 1 MiB gives %d bytes, %v", n, err)
	}
}

// overread is a reader that once, after 40 KiB, says that it gave a byte more than it was asked for.
type overread struct {
	r io.Reader
	n int
}

func (o *overread) Read(b []byte) (int, error) {
	n, err := o.r.Read(b)
	before := o.n
	if o.n += n; before < 40<<10 && o.n >= 40<<10 {
		n = len(b) + 1
	}
	return n, err
}

// TestOverread checks that a wrong count of a reader panics. A byte that was not read would be part of the value.
func TestOverread(t *testing.T) {
	m := resolveModel(t, []byte(recordsSchema), lazetest.NoDocuments)
	ty, a := typ(m, lookup(t, m, "events")), lazetest.Arena()
	text := `[{"kind":"added","id":1,"name":"","email":"` + strings.Repeat("x", 100<<10) + `","tags":[]}]`
	lazetest.Must(lazejson.Decode(a, ty, strings.NewReader(text)))
	n := a.Len()
	lazetest.MustPanic(t, "a reader that reads too much", func() { lazejson.Decode(a, ty, &overread{r: strings.NewReader(text)}) })
	if a.Len() != n {
		t.Errorf("the arena has %d bytes, not %d", a.Len(), n)
	}
}

// pieces is a writer that checks the size of each piece.
type pieces struct {
	out  bytes.Buffer
	most int
	bad  int
}

func (p *pieces) Write(b []byte) (int, error) {
	if len(b) == 0 || len(b) > p.most {
		p.bad++
	}
	return p.out.Write(b)
}

// TestPieces encodes in arenas from the smallest up. Each piece has bytes, and at most 4 KiB or a quarter of the
// arena. The text is the same in all of them, also where an escape or a character is at the end of a piece.
func TestPieces(t *testing.T) {
	m := resolveModel(t, []byte(`{"$schema":"laze:schema","$package":"example:case",
		"r":{"$type":"record","s":"string","strings":{"$type":"list","of":"string"},"bytes":"b64",
		"f64s":{"$type":"list","of":"f64"},"counts":{"$type":"map","key":"string","value":"u64"}},
		"b64":{"$type":"list","of":"u8","$json":{"base64":"std"}}}`), lazetest.NoDocuments)
	const mixed = `a<b>&é\u2028\u2029\"\\\n\u0001 plain text of some length 漢字 \ud83d\ude00`
	// Strings of each length whose bytes are six in the text, so that some fill a piece to its last byte.
	var full strings.Builder
	for n := range 80 {
		fmt.Fprintf(&full, `"%s","%s",`, strings.Repeat("<", n), strings.Repeat(`\u0001`, n))
	}
	text := `{"s":"` + strings.Repeat(mixed, 30) + `","strings":[` + full.String() + `"` + strings.Repeat("<", 700) + `"],"bytes":"` +
		strings.Repeat("AAEC", 400) + `Aw==","f64s":[` + strings.Repeat("-1.2345678901234567e-300,", 100) + `0],"counts":{"` + strings.Repeat("é<", 300) + `":18446744073709551615}}`
	v := lazetest.Must(lazejson.Decode(lazetest.Arena(), typ(m, lookup(t, m, "r")), strings.NewReader(text)))
	block := make([]byte, 64<<10)
	for name, marshal := range map[string]func(io.Writer, *laze.Arena, laze.Value) error{"Marshal": lazejson.Marshal[laze.Value], "MarshalHTML": lazejson.MarshalHTML[laze.Value]} {
		var want string
		for size := len(block); size >= laze.Reserved; size -= 1 + size/500 {
			p := pieces{most: min(4<<10, size/4)}
			p.out.Grow(len(block))
			a := laze.NewArena(block[:size], 1<<24)
			var err error
			if n := testing.AllocsPerRun(1, func() {
				p.out.Reset()
				err = marshal(&p, a, v)
			}); n != 0 && err == nil && !race {
				t.Fatalf("%s in %d bytes: %v allocations", name, size, n)
			}
			if want == "" {
				want = p.out.String()
			}
			if errors.Is(err, laze.ErrTooLarge) && size < 400 {
				continue
			}
			if err != nil || p.bad > 0 || p.out.String() != want {
				t.Fatalf("%s in %d bytes: %v, %d bad pieces, %d bytes, want %d", name, size, err, p.bad, p.out.Len(), len(want))
			}
		}
		if again := lazetest.Must(lazejson.Decode(lazetest.Arena(), v.Type, strings.NewReader(want))); lazetest.Must(lazetest.JSON(again)) != lazetest.Must(lazetest.JSON(v)) {
			t.Errorf("%s: the text decodes to another value", name)
		}
		if html := name == "MarshalHTML"; html == strings.ContainsAny(want, "<>&\u2028\u2029") {
			t.Errorf("%s: %q", name, want[:200])
		}
	}
}
