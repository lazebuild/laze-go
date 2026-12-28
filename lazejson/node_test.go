package lazejson_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"sync"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazejson"
)

// TestNodes checks the codec's fixed offsets. Each node of every suite and bench schema, and of
// schema.json and layout.json, reads as lazelayout's views read it. Each indexed name finds its
// index, and a key that isn't a name misses.
func TestNodes(t *testing.T) {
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
			got, want := lazejson.ReadNode(m, i), viewNode(v)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("type %d: reads as\n%+v\nnot\n%+v", i, got, want)
			}
			for j, k := range got.Names {
				if uint32(j) == got.Rest || uint32(j) == got.Fallback {
					continue // the rest field and the fallback case are not indexed
				}
				if x, ok := lazejson.FindName(m, i, []byte(k)); !ok || x != uint32(j) {
					t.Fatalf("type %d: %q gives %d, %v; want %d", i, k, x, ok, j)
				}
				if _, ok := lazejson.FindName(m, i, append([]byte(k), 0)); ok {
					t.Fatalf("type %d: %q+NUL found", i, k)
				}
				n++
			}
		}
	}
	t.Logf("%d names in %d models", n, len(models))
}

// viewNode reads v as lazejson.ReadNode does, through lazelayout's views.
func viewNode(v layout.Node) lazejson.Node {
	opt := func(o layout.Uint32Option) uint32 {
		if x, ok := o.Get(); ok {
			return x
		}
		return ^uint32(0)
	}
	x := lazejson.Node{
		Kind: uint8(v.Kind()), Height: uint32(v.Height()), Size: v.Size(), Align: uint32(v.Align()),
		Rest: ^uint32(0), Fallback: ^uint32(0),
	}
	if e, ok := v.Shape().Elem(); ok {
		x.Len = e.Len()
	}
	if c, ok := v.Shape().Variant(); ok {
		x.DiscSize = uint32(c.DiscSize())
	}
	if r, ok := v.Shape().Record(); ok {
		x.Fields = r.Fields().Len()
	}
	b, ok := v.Json().Get()
	if !ok {
		return x
	}
	j := b.Get()
	for _, s := range j.Names().All() {
		x.Names = append(x.Names, s.String())
	}
	x.Rest, x.Fallback = opt(j.Rest()), opt(j.Fallback())
	if s, ok := j.Tag().Get(); ok {
		x.Tag = s.String()
	}
	x.Shorthand, x.Untagged, x.Entries = j.Shorthand(), j.Untagged(), j.Entries()
	if x.Untagged {
		for c := range x.Classes {
			x.Classes[c] = opt(j.Classes().At(uint32(c)))
		}
	}
	a, ok := j.Base64().Get()
	x.Base64, x.HasBase64 = uint8(a), ok
	return x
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

// codec is the JSON codec of one type, as the tests call it, with working memory of its own.
type codec struct {
	t    laze.Type
	c    *lazejson.Codec
	work *laze.Work
}

func newCodec(m *laze.Linked, ty uint32) codec {
	return codec{typ(m, ty), new(lazejson.Codec), &laze.Work{Memory: make([]byte, 1<<20)}}
}

func (c codec) Unmarshal(in []byte, a *laze.Arena) (laze.Value, error) {
	return c.c.Unmarshal(c.t, in, a)
}

func (c codec) UnmarshalRead(r io.Reader, a *laze.Arena) (laze.Value, error) {
	return c.c.UnmarshalRead(c.t, r, c.work, a)
}

func (c codec) MarshalWrite(w io.Writer, v laze.Value) error { return c.c.MarshalWrite(w, c.work, v) }

func (c codec) Marshal(v laze.Value) ([]byte, error) { return c.c.MarshalAppend(nil, c.work, v) }

func (c codec) MarshalAppend(dst []byte, v laze.Value) ([]byte, error) {
	return c.c.MarshalAppend(dst, c.work, v)
}

// TestCodecConcurrent runs one schema on several goroutines, each with a Codec of its own.
func TestCodecConcurrent(t *testing.T) {
	c := codec{meta.TypeSchema, new(lazejson.Codec), &laze.Work{Memory: make([]byte, 1<<20)}}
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
			c := codec{meta.TypeSchema, new(lazejson.Codec), &laze.Work{Memory: make([]byte, 1<<20)}}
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
