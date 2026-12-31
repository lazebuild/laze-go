package lazejson_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"sync"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazejson"
)

// TestNames checks the codec's lookup of names. In each node of every suite and bench schema, and of
// schema.json and layout.json, each indexed name finds its index, and a key that isn't a name misses.
func TestNames(t *testing.T) {
	models := []*laze.Linked{&meta.Compiled, &layout.Compiled}
	seen := map[*laze.Linked]bool{}
	for _, c := range loadSuite(t) {
		if !seen[c.m] {
			seen[c.m] = true
			models = append(models, c.m)
		}
	}
	for _, w := range loadWorkloads(t) {
		for _, v := range w.values {
			if m := v.ty.Linked; !seen[m] {
				seen[m] = true
				models = append(models, m)
			}
		}
	}
	n := 0
	for _, m := range models {
		for i, v := range (layout.Layout{VIEW: m.Layout}).Types().All() {
			b, ok := v.Json().Get()
			if !ok {
				continue
			}
			rest, hasRest := b.Get().Rest().Get()
			fallback, hasFallback := b.Get().Fallback().Get()
			for j, s := range b.Get().Names().All() {
				if hasRest && j == rest || hasFallback && j == fallback {
					continue // the rest field and the fallback case are not indexed
				}
				k := []byte(s.String())
				if x, ok := lazejson.FindName(m, i, k); !ok || x != j {
					t.Fatalf("type %d: %q gives %d, %v; want %d", i, k, x, ok, j)
				}
				if _, ok := lazejson.FindName(m, i, append(k, 0)); ok {
					t.Fatalf("type %d: %q+NUL found", i, k)
				}
				n++
			}
		}
	}
	t.Logf("%d names in %d models", n, len(models))
}

// TestNameHash checks the name hash against conformance/names/hash.json.
func TestNameHash(t *testing.T) {
	data, err := os.ReadFile("../.laze/conformance/names/hash.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []struct {
			Key        string
			Seed, Hash uint32
		}
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Cases {
		if h := lazejson.NameHash([]byte(c.Key), c.Seed); h != c.Hash {
			t.Errorf("%q seed %d: %d, want %d", c.Key, c.Seed, h, c.Hash)
		}
	}
}

// typ returns type i of m.
func typ(m *laze.Linked, i uint32) laze.Type { return laze.Type{Linked: m, Index: i} }

// codec is the JSON codec of one type, as the tests call it on a text in memory. It has a reader and an arena
// of its own for the text.
type codec struct {
	t    laze.Type
	in   *bytes.Reader
	text *laze.Arena
}

func codecOf(t laze.Type) codec { return codec{t, new(bytes.Reader), lazetest.Arena()} }

func newCodec(m *laze.Linked, ty uint32) codec { return codecOf(typ(m, ty)) }

func (c codec) Decode(in []byte, a *laze.Arena) (laze.Value, error) {
	c.in.Reset(in)
	return lazejson.Decode(a, c.t, c.in)
}

// Marshal returns the text of v, which the next call overwrites.
func (c codec) Marshal(v laze.Value) ([]byte, error) {
	c.text.Reset()
	text, err := c.text.NewText(func(w io.Writer) error { return lazejson.Marshal(w, c.text, v) })
	return text.Bytes(), err
}

// TestConcurrent runs one schema on several goroutines, each with an arena of its own.
func TestConcurrent(t *testing.T) {
	c := codecOf(meta.TypeSchema)
	v, err := c.Decode(schemaJSON(t), lazetest.Arena())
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
			c := codecOf(meta.TypeSchema)
			a := lazetest.Arena()
			for range 20 {
				a.Reset()
				v, err := c.Decode(schemaJSON(t), a)
				if err != nil {
					t.Error(err)
					return
				}
				if out, err := c.Marshal(v); err != nil || !bytes.Equal(out, want) {
					t.Errorf("encode: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}
