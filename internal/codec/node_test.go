package codec_test

import (
	"reflect"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/codec"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
)

// TestNodes checks the codecs' fixed offsets. Each node of every suite and bench schema, and of
// schema.json and layout.json, reads as lazelayout's views read it. Each indexed name finds its
// index, and a key that isn't a name misses.
func TestNodes(t *testing.T) {
	models := []*laze.Linked{&meta.Compiled, &layout.Compiled}
	seen := map[*laze.Linked]bool{}
	add := func(m *laze.Linked) {
		if !seen[m] {
			seen[m] = true
			models = append(models, m)
		}
	}
	for _, f := range lazetest.ReadCases[struct{}](t, "json") {
		add(f.Model)
	}
	for _, w := range lazetest.ReadWorkloads(t) {
		for _, v := range w.Values {
			add(v.Type.Linked)
		}
	}
	n := 0
	for _, m := range models {
		for i, v := range (layout.Layout{VIEW: m.Layout}).Types().All() {
			got, want := codec.ReadNode(m, i), viewNode(v)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("type %d: reads as\n%+v\nnot\n%+v", i, got, want)
			}
			for j, k := range got.Names {
				if uint32(j) == got.Rest || uint32(j) == got.Fallback {
					continue // the rest field and the fallback case are not indexed
				}
				if x, ok := codec.FindName(m, i, []byte(k)); !ok || x != uint32(j) {
					t.Fatalf("type %d: %q gives %d, %v; want %d", i, k, x, ok, j)
				}
				if _, ok := codec.FindName(m, i, append([]byte(k), 0)); ok {
					t.Fatalf("type %d: %q+NUL found", i, k)
				}
				n++
			}
		}
	}
	t.Logf("%d names in %d models", n, len(models))
}

// viewNode reads v as codec.ReadNode does, through lazelayout's views.
func viewNode(v layout.Node) codec.NodeData {
	opt := func(o layout.Uint32Option) uint32 {
		if x, ok := o.Get(); ok {
			return x
		}
		return ^uint32(0)
	}
	x := codec.NodeData{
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
	var f struct {
		Cases []struct {
			Key        string
			Seed, Hash uint32
		}
	}
	lazetest.ReadSuite(t, "names/hash.json", &f)
	for _, c := range f.Cases {
		if h := codec.NameHash([]byte(c.Key), c.Seed); h != c.Hash {
			t.Errorf("%q seed %d: %d, want %d", c.Key, c.Seed, h, c.Hash)
		}
	}
}
