package bookstore

import (
	"testing"

	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazeprogram"
)

// BenchmarkRulesCheck evaluates book's rules on a book with 100 ISBNs and 100 authors, in one
// arena.
func BenchmarkRulesCheck(b *testing.B) {
	r, err := lazeprogram.NewRules(TypeBook)
	if err != nil {
		b.Fatal(err)
	}
	a := lazetest.Arena()
	bk := lazetest.Must(NewBook(a))
	bk.SetPrice(-1)
	isbn := lazetest.Must(NewStringList(a, 100))
	for i := range isbn.Len() {
		isbn.Set(i, str(a, "978"))
	}
	bk.SetIsbn(isbn)
	au := lazetest.Must(NewAuthorList(a, 100))
	for _, x := range au.All() {
		x.SetGivenName(str(a, "Terry"))
	}
	bk.SetAuthor(au)
	work := lazetest.Arena()
	for b.Loop() {
		work.Reset()
		for _, err := range r.Check(work, bk.VALUE()) {
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}
