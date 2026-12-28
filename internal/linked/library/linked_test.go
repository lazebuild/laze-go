package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/linked/api"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

const shelfJSON = `{"name":"fiction","books":[{"title":"Dune","tags":["sf"],"format":"paper"}],"byIsbn":{"9780441013593":{"title":"Dune","tags":[],"format":"ebook"}},"short":"sf"}`

func typeAt(ty laze.Type, i uint32) laze.Type { return laze.Type{Linked: ty.Linked, Index: i} }

func field(t *testing.T, ty laze.Type, name string) laze.Type {
	t.Helper()
	f, ok := lazetest.FieldOf(ty, name)
	if !ok {
		if name >= "0" && name <= "9" {
			i := uint32(name[0] - '0')
			r, _ := meta.NodeOf(ty).Shape().Record()
			return typeAt(ty, r.Fields().At(i).Type())
		}
		t.Fatalf("no field %s", name)
	}
	return typeAt(ty, f.Type())
}

func elem(ty laze.Type) laze.Type {
	e, _ := meta.NodeOf(ty).Shape().Elem()
	return typeAt(ty, e.Type())
}

// stub returns the nodeImport the local reference chain from ty ends at, if any.
func stub(ty laze.Type) (layout.NodeImport, bool) {
	for range 100 {
		b, ok := meta.NodeOf(ty).Shape().Base()
		if !ok {
			return layout.NodeImport{}, false
		}
		if x, ok := b.Import(); ok {
			return x, true
		}
		if x, ok := b.Alias(); ok {
			ty.Index = x
		} else {
			ty.Index, _ = b.Refines()
		}
	}
	return layout.NodeImport{}, false
}

// link returns the import alias and declaration name a stub, or a refinement of one, names, or "".
func link(ty laze.Type) string {
	k, ok := stub(ty)
	if !ok {
		return ""
	}
	imp := ty.Linked.Imports[k.From()]
	alias, _ := (meta.Schema{VIEW: ty.Linked.Schema}).Uses().Get()
	return alias.At(k.From()).Key().String() + "." + (meta.Schema{VIEW: imp.Schema}).Declarations().At(k.Decl()).Key().String()
}

func TestModelLinksAPI(t *testing.T) {
	imp := (layout.Layout{VIEW: Compiled.Layout}).Imports()
	if imp.Len() != 1 || imp.At(0).String() != api.SchemaHash {
		t.Fatalf("imports %d", imp.Len())
	}
	k, _ := stub(TypeBook)
	decl, _ := api.Compiled.Lookup("book")
	if link(TypeBook) != "api.book" || k.Decl() != decl.Index {
		t.Errorf("book links %q, decl %d", link(TypeBook), k.Decl())
	}
	entry := elem(field(t, TypeShelf, "byIsbn"))
	x, _ := meta.ExprOf(TypeItem)
	v, _ := x.Variant()
	ci := slices.IndexFunc(slices.Collect(func(yield func(string) bool) {
		for _, c := range v.Cases().All() {
			yield(c.Name().String())
		}
	}), func(n string) bool { return n == "book" })
	item, _ := meta.NodeOf(TypeItem).Shape().Variant()
	ct, _ := item.Cases().At(uint32(ci)).Get()
	b, _ := meta.NodeOf(TypeBook).Shape().Base()
	to, _ := b.Alias()
	for name, ty := range map[string]laze.Type{
		"books": elem(field(t, TypeShelf, "books")), "featured": elem(field(t, TypeShelf, "featured")),
		"byIsbn": field(t, entry, "1"), "item.book": typeAt(TypeItem, ct),
	} {
		if ty != typeAt(TypeBook, to) {
			t.Errorf("%s: %v, not book's stub", name, ty)
		}
	}
	if key := field(t, entry, "0"); link(key) != "api.isbn" || meta.NodeOf(key).Kind() != layout.NodeKindU64 {
		t.Errorf("byIsbn's key links %q", link(key))
	}
	short := field(t, TypeShelf, "short")
	if link(short) != "api.title" {
		t.Errorf("short links %q", link(short))
	}
	if tagged, _ := Compiled.Lookup("tagged"); link(TypeTagged) != "api.book" || TypeTagged != tagged {
		t.Errorf("tagged links %q", link(TypeTagged))
	}
	if TypeBook.Deref() != api.TypeBook || TypeTagged.Deref() != api.TypeBook || TypeBook == api.TypeBook {
		t.Error("deref")
	}
	if a := new(laze.Arena); lazetest.Must(NewHolder(a)).VALUE().Type != TypeHolder || Book(lazetest.Must(api.NewBook(a))).VALUE().Type != api.TypeBook {
		t.Error("an alias's Value has the type it names")
	}
}

func TestCodecViewsValidateCopy(t *testing.T) {
	a := new(laze.Arena)
	v, err := new(lazejson.Codec).Unmarshal(TypeShelf, []byte(shelfJSON), a)
	if err != nil {
		t.Fatal(err)
	}
	out, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, v)
	if err != nil || string(out) != shelfJSON {
		t.Fatalf("encodes as %s, %v", out, err)
	}
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, v); err != nil {
		t.Fatal(err)
	}
	shelf := Shelf{VIEW: v.View}
	b := shelf.Books().At(0)
	if b.Title().String() != "Dune" || b.Format() != api.FormatPaper {
		t.Errorf("book %q %v", b.Title().String(), b.Format())
	}
	if v, ok := shelf.ByIsbn().Get(9780441013593); !ok || v.Format() != api.FormatEbook {
		t.Error("byIsbn")
	}
	if _, ok := shelf.Featured().Get(); ok {
		t.Error("featured")
	}

	moved := lazetest.Must(laze.Copy(new(laze.Arena), v))
	if again, _ := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, moved); string(again) != shelfJSON || moved.Type != TypeShelf {
		t.Errorf("copy encodes as %s", again)
	}
	moved = lazetest.Must(laze.Copy(new(laze.Arena), shelf.VALUE()))
	if again, _ := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, moved); string(again) != shelfJSON {
		t.Errorf("copy of the view encodes as %s", again)
	}
	book := lazetest.Must(laze.Copy(new(laze.Arena), laze.Value{Type: TypeBook, View: b.VIEW}))
	if b := (Book{VIEW: book.View}); book.Type != TypeBook || b.Title().String() != "Dune" || b.Tags().At(0).String() != "sf" {
		t.Errorf("copied linked book %q", b.Title().String())
	}

	const itemJSON = `{"kind":"book","title":"Dune","tags":[],"format":"paper"}`
	a.Reset()
	v, err = new(lazejson.Codec).Unmarshal(TypeItem, []byte(itemJSON), a)
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := (Item{VIEW: v.View}).Book(); !ok || b.Title().String() != "Dune" {
		t.Error("item's book")
	}
	if out, _ := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, v); string(out) != itemJSON {
		t.Errorf("item encodes as %s", out)
	}
}

// An option of an imported box gets and sets the value through api's box.
func TestOptionOfImportedBox(t *testing.T) {
	if n := meta.NodeOf(field(t, TypeHolder, "head")); n.Size() != 8 {
		t.Fatalf("head is %d bytes", n.Size())
	}
	for _, in := range []string{`{"head":{"title":"Ubik","tags":[],"format":"ebook"}}`, `{}`} {
		v, err := new(lazejson.Codec).Unmarshal(TypeHolder, []byte(in), new(laze.Arena))
		if err != nil {
			t.Fatal(err)
		}
		box, ok := (Holder{VIEW: v.View}).Head().Get()
		if ok != (in != "{}") || ok && box.Get().Format() != api.FormatEbook {
			t.Errorf("%s: head %v", in, ok)
		}
		if out, _ := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, v); string(out) != in {
			t.Errorf("encodes as %s", out)
		}
	}
	a := new(laze.Arena)
	h := lazetest.Must(NewHolder(a))
	box := lazetest.Must(api.NewBoxed(a))
	h.Head().Set(box)
	box.Get().SetFormat(api.FormatEbook)
	if b, ok := h.Head().Get(); !ok || b.Get().Format() != api.FormatEbook {
		t.Error("set through the box")
	}
	h.Head().Clear()
	if _, ok := h.Head().Get(); ok {
		t.Error("clear")
	}
}

// violations checks v with the rules of its type and returns each violation as its path and rule.
func violations(v laze.Value) ([]string, error) {
	r, err := lazeprogram.NewRules(v.Type)
	if err != nil {
		return nil, err
	}
	var out []string
	for x, err := range r.Check(&laze.Work{Memory: make([]byte, 1<<20)}, v) {
		if err != nil {
			return out, err
		}
		out = append(out, x.Path()+" "+x.Rule.String())
	}
	return out, nil
}

func TestRulesAcrossLinks(t *testing.T) {
	check := func(ty, as laze.Type, in string) []string {
		t.Helper()
		v, err := new(lazejson.Codec).Unmarshal(as, []byte(in), new(laze.Arena))
		if err != nil {
			t.Fatal(err)
		}
		out, err := violations(laze.Value{Type: ty, View: v.View})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if vs := check(TypeShelf, TypeShelf, shelfJSON); vs != nil {
		t.Errorf("violations %q", vs)
	}
	long := strings.Replace(shelfJSON, `"short":"sf"`, `"short":"too long a title"`, 1)
	if vs := check(TypeShelf, TypeShelf, long); !slices.Equal(vs, []string{"/short maxLength"}) {
		t.Errorf("violations %q", vs)
	}
	const untagged = `{"title":"Dune","tags":[],"format":"paper"}`
	if vs := check(TypeTagged, api.TypeBook, untagged); !slices.Equal(vs, []string{" tagged"}) {
		t.Errorf("tagged: violations %q", vs)
	}
	if vs := check(api.TypeBook, api.TypeBook, untagged); vs != nil {
		t.Errorf("book: violations %q", vs)
	}
}

// resolve builds the package name from the documents docs maps package names to.
func resolve(name string, docs map[string]string) (*laze.Linked, error) {
	return lazetest.Build(docs[name], func(name string) ([]byte, error) {
		d, ok := docs[name]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(d), nil
	})
}

// docs reads api's and library's documents.
func docs(t *testing.T) map[string]string {
	t.Helper()
	apiDoc, err := os.ReadFile("../api/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	lib, err := os.ReadFile("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"example:api": string(apiDoc), "example:library": string(lib)}
}

// A book with a field named as item's tag collides with it, which the resolver finds reading api's
// package.
func TestTagCollisionAcrossLinks(t *testing.T) {
	d := docs(t)
	d["example:api"] = strings.Replace(d["example:api"], `"format": "format"`, `"kind": "format"`, 1)
	_, err := resolve("example:library", d)
	var e *lazeschema.Error
	if !errors.As(err, &e) || e.Package != "example:library" || e.Code != "tag_type" || e.Pointer != "/item/book" {
		t.Errorf("error %v", err)
	}
}

// The resolver gives the packages laze gen embedded, linked as generated code links them.
func TestResolveMatchesGenerated(t *testing.T) {
	l, err := resolve("example:library", docs(t))
	if err != nil {
		t.Fatal(err)
	}
	for i, x := range [][2]*laze.Linked{{l.Imports[0], &api.Compiled}, {l, &Compiled}} {
		if got, want := x[0], x[1]; string(got.Schema.Arena.Bytes()) != string(want.Schema.Arena.Bytes()) || got.Hash != want.Hash {
			t.Errorf("package %d differs from the generated one", i)
		}
	}
}

// A type linked to another writes its target's JSON. Book is a link without rules, so
// api.Book's Value is used for it. Tagged adds rules, so its value is written out.
func TestValueTypes(t *testing.T) {
	const in = `{"title":"Dune","tags":[],"format":"paper"}`
	v, err := new(lazejson.Codec).Unmarshal(TypeBook, []byte(in), new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	if v.Type != TypeBook {
		t.Errorf("decoded type %v", v.Type)
	}
	b := Book{VIEW: v.View}
	for _, ty := range []laze.Type{TypeBook, TypeTagged, api.TypeBook} {
		if out, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, laze.Value{Type: ty, View: b.VIEW}); err != nil || string(out) != in {
			t.Errorf("encodes as %s, %v", out, err)
		}
	}

	if vs, err := violations(b.VALUE()); err != nil || vs != nil {
		t.Errorf("book: %v %v", vs, err)
	}
	if vs, err := violations(laze.Value{Type: TypeTagged, View: b.VIEW}); err != nil || !slices.Equal(vs, []string{" tagged"}) {
		t.Errorf("tagged: %v %v", vs, err)
	}
}

type packer struct{}

func (packer) Pack(_ context.Context, _ *laze.Work, in PackerPackInput, out api.Labels) error {
	s, err := out.VIEW.Arena.NewString(fmt.Sprint(in.Labels.At(0), in.Dims.At(0), in.Dims.At(1), in.Dims.At(2)))
	if err != nil {
		return err
	}
	out.Set(0, s)
	return nil
}

// TestImportedFixedLists passes imported lists of fixed length, which lie in place, as fields,
// arguments and a result.
func TestImportedFixedLists(t *testing.T) {
	var a, out laze.Arena
	var codec lazejson.Codec
	v, err := codec.Unmarshal(TypeParcel, []byte(`{"dims":[1,2,3],"labels":["box"]}`), &a)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPacker(ImplementPacker(packer{}))
	if err != nil {
		t.Fatal(err)
	}
	parcel := Parcel{VIEW: v.View}
	packed := lazetest.Must(api.NewLabels(&out))
	if err := p.Pack(t.Context(), &laze.Work{Memory: make([]byte, 1<<20)}, PackerPackInput{Dims: parcel.Dims(), Labels: parcel.Labels()}, packed); err != nil {
		t.Fatal(err)
	}
	if got := packed.At(0).String(); got != "box 1 2 3" {
		t.Errorf("packed %q", got)
	}
}
