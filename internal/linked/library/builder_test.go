package library

import (
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/linked/api"
	"laze.build/laze/lazejson"
)

// TestBuilders builds a shelf through linked builders: a list of api books, one with tags and one
// zero, and a map whose repeated key drops an entry with its tags.
func TestBuilders(t *testing.T) {
	a := new(laze.Arena)
	str := func(s string) laze.String { return lazetest.Must(a.NewString(s)) }
	s := lazetest.Must(NewShelf(a))
	s.SetName(str("fiction"))
	books := BuildApiBookList(a)
	b := lazetest.Must(books.Append())
	b.SetTitle(str("Dune"))
	tags := api.BuildStringList(a)
	lazetest.Check(tags.Append(str("sf")))
	b.SetTags(lazetest.Must(tags.Finish()))
	lazetest.Must(books.Append())
	s.SetBooks(lazetest.Must(books.Finish()))
	m := BuildUint64ApiBookMap(a)
	e := lazetest.Must(m.Insert(9780441013593))
	e.SetTitle(str("old"))
	old := lazetest.Must(api.NewStringList(a, 1))
	old.Set(0, str("x"))
	e.SetTags(old)
	e = lazetest.Must(m.Insert(9780441013593))
	e.SetTitle(str("Dune"))
	e.SetFormat(api.FormatEbook)
	s.SetByIsbn(lazetest.Must(m.Finish()))
	s.SetShort(str("sf"))
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, s.VALUE()); err != nil {
		t.Fatal(err)
	}
	out, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, s.VALUE())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"name":"fiction","books":[{"title":"Dune","tags":["sf"],"format":"paper"},{"title":"","tags":[],"format":"paper"}],"byIsbn":{"9780441013593":{"title":"Dune","tags":[],"format":"ebook"}},"short":"sf"}`
	if string(out) != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}
	if l := s.Books().At(1).Tags().L; l.Offset() != 0 || l.Len() != 0 {
		t.Errorf("zero book's tags (%d, %d), want (0, 0)", l.Offset(), l.Len())
	}
}
