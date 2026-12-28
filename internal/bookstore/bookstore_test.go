package bookstore

import (
	_ "embed"
	"slices"
	"strconv"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
)

//go:embed schema.json
var doc []byte

func goodOmens(a *laze.Arena) Book {
	b := lazetest.Must(NewBook(a))
	b.SetPath(str(a, "publishers/lazebuild/books/good-omens"))
	isbn := lazetest.Must(NewStringList(a, 1))
	isbn.Set(0, str(a, "978-0060853983"))
	b.SetIsbn(isbn)
	b.SetPrice(1099)
	b.SetPublished(true)
	b.SetEdition(1)
	authors := lazetest.Must(NewAuthorList(a, 2))
	for i, name := range [][2]string{{"Terry", "Pratchett"}, {"Neil", "Gaiman"}} {
		au := authors.At(uint32(i))
		au.SetGivenName(str(a, name[0]))
		au.SetFamilyName(str(a, name[1]))
	}
	b.SetAuthor(authors)
	return b
}

func authors(b Book) []string {
	var out []string
	for _, au := range b.Author().All() {
		out = append(out, au.GivenName().String()+" "+au.FamilyName().String())
	}
	return out
}

func TestBuildReadCopy(t *testing.T) {
	a := new(laze.Arena)
	b := goodOmens(a)
	if b.Path().String() != "publishers/lazebuild/books/good-omens" || b.Price() != 1099 || !b.Published() {
		t.Fatalf("read back %q %d %v", b.Path(), b.Price(), b.Published())
	}
	want := []string{"Terry Pratchett", "Neil Gaiman"}
	if got := authors(b); !slices.Equal(got, want) {
		t.Fatalf("authors %q", got)
	}
	if b.Author().Len() != 2 || b.Author().At(1).FamilyName().String() != "Gaiman" {
		t.Fatalf("author 1 %q", b.Author().At(1).FamilyName())
	}

	dst := new(laze.Arena)
	lazetest.Must(dst.New(100, 1))
	c := Book{VIEW: lazetest.Must(laze.Copy(dst, b.VALUE())).View}
	clear(a.Bytes())
	if got := authors(c); !slices.Equal(got, want) || c.Isbn().At(0).String() != "978-0060853983" || c.Price() != 1099 {
		t.Fatalf("copy: authors %q", got)
	}

	au := Author{VIEW: lazetest.Must(laze.Copy(new(laze.Arena), c.Author().At(0).VALUE())).View}
	if au.GivenName().String() != "Terry" {
		t.Errorf("copied author %q", au.GivenName())
	}

	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, c.VALUE()); err != nil {
		t.Fatal(err)
	}
	r, err := lazeprogram.NewRules(TypeBook)
	if err != nil {
		t.Fatal(err)
	}
	c.SetPrice(-1)
	var vs []string
	for v, err := range r.Check(&laze.Work{Memory: make([]byte, 1<<20)}, c.VALUE()) {
		if err != nil {
			t.Fatal(err)
		}
		vs = append(vs, v.Rule.String())
	}
	if len(vs) != 1 || vs[0] != "price.non_negative" {
		t.Fatalf("violations %v", vs)
	}
}

func TestEnum(t *testing.T) {
	a := new(laze.Arena)
	e := lazetest.Must(NewError(a))
	e.SetCode(CodePermissionDenied)
	e.SetMessage(str(a, "no access"))
	if e.Code() != CodePermissionDenied || e.Code().String() != "permissionDenied" || Code(7).String() != "Code(7)" {
		t.Fatalf("code %v", e.Code())
	}
}

// resolve compiles schema.json.
func resolve() (*laze.Linked, error) {
	return lazetest.Build(string(doc), lazetest.NoDocuments)
}

// TestCompiled checks that Compiled is schema.json compiled, and each declared view's Value has its
// declared type.
func TestCompiled(t *testing.T) {
	l, err := resolve()
	if err != nil {
		t.Fatal(err)
	}
	if string(l.Schema.Arena.Bytes()) != string(Compiled.Schema.Arena.Bytes()) || l.Hash != SchemaHash {
		t.Fatal("Compiled isn't schema.json compiled")
	}
	a := new(laze.Arena)
	for name, v := range map[string]laze.Value{"author": lazetest.Must(NewAuthor(a)).VALUE(), "book": lazetest.Must(NewBook(a)).VALUE(),
		"error": lazetest.Must(NewError(a)).VALUE(), "getBookRequest": lazetest.Must(NewGetBookRequest(a)).VALUE(), "rack": lazetest.Must(NewRack(a)).VALUE()} {
		if want, ok := Compiled.Lookup(name); !ok || v.Type != want {
			t.Errorf("%s: Value's type %v, want %v", name, v.Type, want)
		}
	}
	if ty, ok := Compiled.Lookup("nope"); ok || ty != (laze.Type{}) {
		t.Errorf("Lookup of a missing name: %v %v", ty, ok)
	}
}

// BenchmarkRules loads book's rules.
func BenchmarkRules(b *testing.B) {
	for b.Loop() {
		if _, err := lazeprogram.NewRules(TypeBook); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAuthors(b *testing.B) {
	a := new(laze.Arena)
	bk := lazetest.Must(NewBook(a))
	au := lazetest.Must(NewAuthorList(a, 1000))
	terry := str(a, "Terry")
	for _, x := range au.All() {
		x.SetGivenName(terry)
	}
	bk.SetAuthor(au)
	b.ResetTimer()
	for b.Loop() {
		n := uint32(0)
		l := bk.Author()
		for i := range l.Len() {
			n += l.At(i).GivenName().Len()
		}
		if n != 5000 {
			b.Fatal(n)
		}
	}
}

func BenchmarkAuthorsAll(b *testing.B) {
	a := new(laze.Arena)
	bk := lazetest.Must(NewBook(a))
	au := lazetest.Must(NewAuthorList(a, 1000))
	terry := str(a, "Terry")
	for _, x := range au.All() {
		x.SetGivenName(terry)
	}
	bk.SetAuthor(au)
	b.ResetTimer()
	for b.Loop() {
		n := uint32(0)
		for _, au := range bk.Author().All() {
			n += au.GivenName().Len()
		}
		if n != 5000 {
			b.Fatal(n)
		}
	}
}

func TestContainers(t *testing.T) {
	a := new(laze.Arena)
	s := lazetest.Must(NewRack(a))
	if _, ok := s.Label().Get(); ok {
		t.Fatal("zero label is set")
	}
	s.Label().Set(str(a, "fiction"))
	counts := BuildStringUint32Map(a)
	lazetest.Check(counts.Set("pratchett", 41))
	s.SetCounts(lazetest.Must(counts.Finish()))
	s.Dims().Set(2, 90)
	codes := lazetest.Must(NewCodeList(a, 1))
	codes.Set(0, CodeInternal)
	s.SetCodes(codes)
	s.Featured().Init().SetPath(str(a, "good-omens"))
	n := lazetest.Must(NewRackBox(a))
	s.Next().Set(n)
	n.Get().Label().Set(str(a, "next"))

	c := Rack{VIEW: lazetest.Must(laze.Copy(new(laze.Arena), s.VALUE())).View}
	clear(a.Bytes())
	if l, ok := c.Label().Get(); !ok || l.String() != "fiction" {
		t.Errorf("label %v %q", ok, l)
	}
	if e := c.Counts().At(0); c.Counts().Len() != 1 || e.Key().String() != "pratchett" || e.Value() != 41 {
		t.Errorf("counts %d %q %d", c.Counts().Len(), e.Key(), e.Value())
	}
	var dims []uint16
	for _, d := range c.Dims().All() {
		dims = append(dims, d)
	}
	if !slices.Equal(dims, []uint16{0, 0, 90}) || c.Codes().At(0) != CodeInternal {
		t.Errorf("dims %v codes %v", dims, c.Codes().At(0))
	}
	if b, ok := c.Featured().Get(); !ok || b.Path().String() != "good-omens" {
		t.Errorf("featured %v %q", ok, b.Path())
	}
	nb, ok := c.Next().Get()
	next := nb.Get()
	if l, _ := next.Label().Get(); !ok || l.String() != "next" {
		t.Errorf("next %v %q", ok, l)
	}
	if _, ok := next.Next().Get(); ok {
		t.Error("next has a next")
	}
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, c.VALUE()); err != nil {
		t.Fatal(err)
	}
	c.Featured().Clear()
	c.Next().Clear()
	if _, ok := c.Featured().Get(); ok {
		t.Error("cleared featured is set")
	}
	if _, ok := c.Next().Get(); ok {
		t.Error("cleared next is set")
	}
}

// The copy goes into the arena it is copied from, which grows as it copies.
func TestCopySameArena(t *testing.T) {
	a := laze.MakeArena(make([]byte, 0, 64), laze.MaxSize)
	s := lazetest.Must(NewRack(&a))
	s.Label().Set(str(&a, "parent"))
	n := lazetest.Must(NewRackBox(&a))
	s.Next().Set(n)
	n.Get().Label().Set(str(&a, "child"))
	b := BuildStringUint32Map(&a)
	lazetest.Check(b.Set("pratchett", 41))
	s.SetCounts(lazetest.Must(b.Finish()))
	c := Rack{VIEW: lazetest.Must(laze.Copy(&a, s.VALUE())).View}
	for _, x := range []Rack{s, c} {
		if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, x.VALUE()); err != nil {
			t.Fatal(err)
		}
		nb, _ := x.Next().Get()
		next := nb.Get()
		l, _ := x.Label().Get()
		nl, _ := next.Label().Get()
		if v, _ := x.Counts().Get("pratchett"); l.String() != "parent" || nl.String() != "child" || v != 41 {
			t.Errorf("at %d: label %q, next %q, count %d", x.VIEW.Offset, l, nl, v)
		}
	}
	if c.VIEW.Offset <= s.VIEW.Offset {
		t.Errorf("copy at %d, before its source", c.VIEW.Offset)
	}
}

func BenchmarkResolve(b *testing.B) {
	for b.Loop() {
		if _, err := resolve(); err != nil {
			b.Fatal(err)
		}
	}
}

func counts(m StringUint32Map) []string {
	var out []string
	for _, e := range m.All() {
		out = append(out, e.Key().String()+"="+strconv.Itoa(int(e.Value())))
	}
	return out
}

func TestMapGet(t *testing.T) {
	a := new(laze.Arena)
	s := lazetest.Must(NewRack(a))
	b := BuildStringUint32Map(a)
	for _, k := range []string{"pratchett", "gaiman", "", "pratchet", "adams"} {
		lazetest.Check(b.Set(k, uint32(len(k))))
	}
	lazetest.Check(b.Set("gaiman", 7))
	s.SetCounts(lazetest.Must(b.Finish()))
	m := s.Counts()
	want := []string{"=0", "adams=5", "gaiman=7", "pratchet=8", "pratchett=9"}
	if got := counts(m); !slices.Equal(got, want) {
		t.Fatalf("counts %q", got)
	}
	if v, ok := m.Get("pratchet"); !ok || v != 8 {
		t.Errorf("get pratchet %d %v", v, ok)
	}
	if v, ok := m.Get("pratchetts"); ok || v != 0 {
		t.Errorf("get pratchetts %d %v", v, ok)
	}
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, s.VALUE()); err != nil {
		t.Fatal(err)
	}
}

// TestMapUnsorted points keys at other strings, which Validate catches. A map is sorted only as its
// builder, decoding and Copy build it.
func TestMapUnsorted(t *testing.T) {
	a := new(laze.Arena)
	s := lazetest.Must(NewRack(a))
	b := BuildStringUint32Map(a)
	for _, k := range []string{"c", "a", "b"} {
		lazetest.Check(b.Set(k, 1))
	}
	s.SetCounts(lazetest.Must(b.Finish()))
	m := s.Counts()
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, s.VALUE()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		i   uint32
		key string
		at  uint32
	}{{0, "b", 1}, {0, "d", 1}, {2, "a", 2}, {2, "b", 2}} {
		e := m.At(c.i).VIEW
		was := e.Str(0)
		e.PutStr(0, str(a, c.key))
		_, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, s.VALUE())
		if e, ok := err.(*laze.ValidateError); !ok || e.Code != "unsorted_map" || e.Offset != m.At(c.at).VIEW.Offset {
			t.Errorf("key %d %q: %v", c.i, c.key, err)
		}
		e.PutStr(0, was)
	}
}

func TestJSON(t *testing.T) {
	b := goodOmens(new(laze.Arena))
	out, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, b.VALUE())
	if err != nil {
		t.Fatal(err)
	}
	v, err := new(lazejson.Codec).Unmarshal(TypeBook, out, new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	if v.Type != TypeBook {
		t.Fatalf("decoded type %v", v.Type)
	}
	if got := authors(Book{VIEW: v.View}); !slices.Equal(got, authors(b)) {
		t.Fatalf("decoded authors %v", got)
	}
	if again, _ := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, v); string(again) != string(out) {
		t.Fatalf("%s encodes as %s", out, again)
	}
}
