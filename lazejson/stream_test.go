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
)

// window is the size of a new window of UnmarshalRead.
const window = 1 << 14

// sized is a reader that gives r's bytes in reads of its sizes in turn.
type sized struct {
	r     io.Reader
	sizes []int
	i     int
}

func (s *sized) Read(b []byte) (int, error) {
	n := min(s.sizes[s.i%len(s.sizes)], len(b))
	s.i++
	return s.r.Read(b[:n])
}

// TestReadWindow checks that a text longer than the window decodes from reads of any size as it does
// from memory, and that the window holds only what the decoder reads again.
func TestReadWindow(t *testing.T) {
	m := resolveModel(t, []byte(`{"$schema":"laze:schema","$package":"example:case",
		"shape":{"$type":"variant","$json":{"tag":"kind"},"circle":"circle","named":"named"},
		"circle":{"$type":"record","r":"f64","note":"string"},
		"named":{"$type":"record","name":"string","tags":{"$type":"map","key":"string","value":"u32"}},
		"shapes":{"$type":"list","of":"shape"}}`), lazetest.NoDocuments)
	c := newCodec(m, lookup(t, m, "shapes"))
	var shapes []string
	for i := range 4000 {
		if i%2 == 0 {
			shapes = append(shapes, fmt.Sprintf(`{"note":"%s\u00e9\n","r":%d.5e1,"kind":"circle"}`, strings.Repeat("x", i%97), i))
		} else {
			shapes = append(shapes, fmt.Sprintf(`{"kind":"named","name":"n%d","tags":{"a":%d,"b\"c":2}}`, i, i))
		}
	}
	text := "[" + strings.Join(shapes, ", ") + "]"
	whole := new(laze.Arena)
	if _, err := c.Unmarshal([]byte(text), whole); err != nil {
		t.Fatal(err)
	}
	fixed := laze.MakeArena(nil, laze.Reserved+window)
	c.work = &fixed
	for _, sizes := range [][]int{{1}, {3, 7}, {window - 1, 5}, {window}} {
		a := new(laze.Arena)
		if _, err := c.UnmarshalRead(&sized{r: strings.NewReader(text), sizes: sizes}, a); err != nil || !bytes.Equal(a.Bytes(), whole.Bytes()) {
			t.Errorf("reads of %d: %v, or another value", sizes, err)
		}
	}

	var tags []string
	for i := range 3000 {
		tags = append(tags, fmt.Sprintf(`"k%d":%d`, i, i))
	}
	all := strings.Join(tags, ",")
	first := `[{"kind":"named","name":"n","tags":{` + all + `}}]`
	last := `[{"name":"n","tags":{` + all + `},"kind":"named"}]`
	if _, err := c.UnmarshalRead(strings.NewReader(first), new(laze.Arena)); err != nil {
		t.Errorf("the tag first: %v", err)
	}
	if code, _ := codeAt(second(c.UnmarshalRead(strings.NewReader(last), new(laze.Arena)))); code != "too_large" {
		t.Errorf("the tag last: %q, want too_large for the object that the window keeps", code)
	}

	a := new(laze.Arena)
	r := io.MultiReader(strings.NewReader(text[:window+100]), iotest.ErrReader(errGone))
	if _, err := c.UnmarshalRead(r, a); !errors.Is(err, errGone) || a.Len() != 0 {
		t.Errorf("a reader's error: %v, with %d bytes in the arena", err, a.Len())
	}
}

// TestWindowEnds checks that a text that ends where a full window does, cut anywhere in a token,
// fails from a reader where it does in memory.
func TestWindowEnds(t *testing.T) {
	m := resolveModel(t, []byte(`{"$schema":"laze:schema","$package":"example:case",
		"strs":{"$type":"list","of":"string"},"nums":{"$type":"list","of":"f64"},
		"tags":{"$type":"map","key":"string","value":"u32"}}`), lazetest.NoDocuments)
	for _, x := range []struct{ name, open, item string }{{"strs", "[", `"a\u00e9",`}, {"nums", "[", "1.5e1,"}, {"tags", "{", `"a":1,`}} {
		c := newCodec(m, lookup(t, m, x.name))
		for pad := range len(x.item) {
			text := (strings.Repeat(" ", pad) + x.open + strings.Repeat(x.item, window))[:window]
			want, at := codeAt(second(c.Unmarshal([]byte(text), new(laze.Arena))))
			got, gotAt := codeAt(second(c.UnmarshalRead(strings.NewReader(text), new(laze.Arena))))
			if want == "" || got != want || gotAt != at {
				t.Errorf("%s after %d spaces: %q at %d, want %q at %d", x.name, pad, got, gotAt, want, at)
			}
		}
	}
}

// TestReadFits checks that a value read a byte at a time fits in the arenas that it fits in from memory.
func TestReadFits(t *testing.T) {
	m := resolveModel(t, []byte(`{"$schema":"laze:schema","$package":"example:case",
		"r":{"$type":"record","aLongName":"string","tags":{"$type":"map","key":"string","value":"u8"}}}`), lazetest.NoDocuments)
	c := newCodec(m, lookup(t, m, "r"))
	const text = `{"aLongName":"a\u00e9","tags":{"a longer key":1,"b":2}}`
	fits := 0
	for size := laze.Reserved; size < 200; size++ {
		a, b := laze.MakeArena(nil, uint32(size)), laze.MakeArena(nil, uint32(size))
		want, at := codeAt(second(c.Unmarshal([]byte(text), &a)))
		got, gotAt := codeAt(second(c.UnmarshalRead(iotest.OneByteReader(strings.NewReader(text)), &b)))
		if got != want || gotAt != at {
			t.Errorf("an arena of %d bytes: %q at %d, want %q at %d", size, got, gotAt, want, at)
		}
		if want == "" {
			fits++
		}
	}
	if fits == 0 || fits == 200-laze.Reserved {
		t.Errorf("%d of the decodes fit", fits)
	}
}

func second[T any](_ T, err error) error { return err }

// TestWritePieces checks that a long string and long bytes are written in pieces, as MarshalAppend
// gives them.
func TestWritePieces(t *testing.T) {
	m := resolveModel(t, []byte(`{"$schema":"laze:schema","$package":"example:case",
		"both":{"$type":"record","text":"string","bytes":"blob"},
		"blob":{"$type":"list","of":"u8","$json":{"base64":"std"}}}`), lazetest.NoDocuments)
	c := newCodec(m, lookup(t, m, "both"))
	in := []byte(`{"text":"` + strings.Repeat(`\u0001é\"`, 9000) + `","bytes":"` + strings.Repeat("YWJj", 9000) + `YQ=="}`)
	v, err := c.Unmarshal(in, new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	most := 0
	w := writerFunc(func(b []byte) (int, error) {
		most = max(most, len(b))
		return out.Write(b)
	})
	if err := c.MarshalWrite(w, v); err != nil {
		t.Fatal(err)
	}
	if want, _ := c.Marshal(v); !bytes.Equal(out.Bytes(), want) {
		t.Error("other text than MarshalAppend's")
	}
	if most > 10<<10 {
		t.Errorf("a piece of %d bytes", most)
	}
}

type writerFunc func(b []byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
