package catalog_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/catalog"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazehtml"
)

// shop is a shop of one book, "Dune" at 9.
type shop struct{}

func (shop) Find(_ context.Context, a *laze.Arena, title laze.String) (catalog.Book, error) {
	if title.String() != "Dune" {
		return catalog.Book{}, errors.New("no such book")
	}
	book, err := catalog.NewBook(a)
	if err != nil {
		return book, err
	}
	name, err := a.NewString("Dune")
	if err != nil {
		return book, err
	}
	book.SetTitle(name)
	book.SetPrice(9)
	return book, nil
}

func (shop) Count(_ context.Context, _ *laze.Arena, format catalog.Format, shelf catalog.Shelf, inStock bool) (uint32, error) {
	if format == catalog.FormatPaper && shelf&catalog.ShelfNew != 0 && inStock {
		return 1, nil
	}
	return 0, nil
}

func (shop) Price(_ context.Context, _ *laze.Arena, book catalog.Book) (uint64, error) {
	return uint64(book.Price()) * 100, nil
}

func (shop) Blurb(_ context.Context, _ *laze.Arena, _ catalog.Book, out lazehtml.Html) (lazehtml.Html, error) {
	return out, nil
}

func (shop) Cover(_ context.Context, _ *laze.Arena, data catalog.Uint8List) (catalog.Uint8List, error) {
	return data, nil
}

func (shop) Title(_ context.Context, _ *laze.Arena, book catalog.Book) (laze.String, error) {
	return book.Title(), nil
}

func (shop) Restock(context.Context, *laze.Arena) error { return nil }

func (shop) Name(_ context.Context, a *laze.Arena) (laze.String, error) { return a.NewString("Books") }

// results holds a result of each func.
type results struct {
	book        catalog.Book
	count       uint32
	price       uint64
	blurb       lazehtml.Html
	cover       catalog.Uint8List
	title, name laze.String
}

var pages = []byte{1, 2}

// callAll calls each func of c, those that take a book with the one that Find gives.
func callAll(c catalog.Catalog, a *laze.Arena) (r results, err error) {
	ctx := context.Background()
	dune, _ := a.NewString("Dune")
	blurb, _ := a.NewString("<i>Dune</i>")
	cover, _ := a.NewBytes(pages)
	var errs [8]error
	r.book, errs[0] = c.Find(ctx, a, dune)
	r.count, errs[1] = c.Count(ctx, a, catalog.FormatPaper, catalog.ShelfNew, true)
	r.price, errs[2] = c.Price(ctx, a, r.book)
	r.blurb, errs[3] = c.Blurb(ctx, a, r.book, lazehtml.TrustHtml(blurb))
	r.cover, errs[4] = c.Cover(ctx, a, catalog.Uint8List{L: cover})
	r.title, errs[5] = c.Title(ctx, a, r.book)
	errs[6] = c.Restock(ctx, a)
	r.name, errs[7] = c.Name(ctx, a)
	for _, err := range errs {
		if err != nil {
			return r, err
		}
	}
	return r, nil
}

func TestCallsHostCode(t *testing.T) {
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(shop{})))
	a := lazetest.Arena()
	for range 2 {
		r, err := callAll(c, a)
		if err != nil {
			t.Fatal(err)
		}
		if r.book.Title().String() != "Dune" || r.book.Price() != 9 || r.count != 1 || r.price != 900 ||
			r.blurb.String() != "<i>Dune</i>" || !bytes.Equal(r.cover.Bytes(), pages) ||
			r.title.String() != "Dune" || r.name.String() != "Books" {
			t.Errorf("the results are %q at %d, %d, %d, %q, %v, %q and %q", r.book.Title(), r.book.Price(), r.count,
				r.price, r.blurb, r.cover.Bytes(), r.title, r.name)
		}
	}

	ctx := context.Background()
	if _, err := c.Find(ctx, a, lazetest.Must(a.NewString("Emma"))); err == nil || err.Error() != "no such book" {
		t.Errorf("Find of a missing book: %v", err)
	}
	// A result needs room for the book, and then for its title.
	for _, room := range []int{0, 20} {
		a := laze.NewArena(make([]byte, laze.Reserved+4+room), 1<<24)
		if _, err := c.Find(ctx, a, lazetest.Must(a.NewString("Dune"))); !errors.Is(err, laze.ErrTooLarge) {
			t.Errorf("Find with %d bytes free: %v", room, err)
		}
	}
	// A value argument that is not a book fails, as the implementation validates it.
	bad := laze.OpenArena(bytes.Repeat([]byte{0xff}, 32))
	var e *laze.CallError
	if _, err := c.Price(ctx, a, catalog.Book{VIEW: laze.View{Arena: bad, Offset: 8}}); !errors.As(err, &e) || e.Code != "call_failed" {
		t.Errorf("Price of a bad book: %v", err)
	}
}

// found is host code that finds one book, wherever that is.
type found struct {
	catalog.Catalog
	book catalog.Book
}

func (f found) Find(context.Context, *laze.Arena, laze.String) (catalog.Book, error) {
	return f.book, nil
}

// A result of another arena, as an argument may be, is copied to that of the call. One that is not valid fails there.
func TestResultOfAnotherArena(t *testing.T) {
	ctx := context.Background()
	from := lazetest.Arena()
	book := lazetest.Must(shop{}.Find(ctx, from, lazetest.Must(from.NewString("Dune"))))
	find := func(a *laze.Arena, book catalog.Book) (catalog.Book, error) {
		return lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(found{shop{}, book}))).Find(ctx, a, laze.String{})
	}
	a := lazetest.Arena()
	got, err := find(a, book)
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(shop{})))
	title := lazetest.Must(c.Title(ctx, a, book))
	from.Reset()
	lazetest.Must(from.NewBytes(bytes.Repeat([]byte{0xff}, 64)))
	if err != nil || got.Title().String() != "Dune" || got.Price() != 9 || title.String() != "Dune" {
		t.Errorf("%q at %d, %q, %v", got.Title(), got.Price(), title, err)
	}
	if _, err := find(a, book); err == nil || !strings.HasPrefix(err.Error(), "call_failed: the result is not valid: ") {
		t.Errorf("a result that is not valid: %v", err)
	}
	lazetest.MustPanic(t, "a result of no arena", func() { find(a, catalog.Book{}) })
}

// discount is host code that calls the catalog it wraps, in the arena it was given.
type discount struct{ catalog.Catalog }

func (d discount) Price(ctx context.Context, a *laze.Arena, book catalog.Book) (uint64, error) {
	price, err := d.Catalog.Price(ctx, a, book)
	return price - 100, err
}

func TestCatalogWrapsAnother(t *testing.T) {
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(shop{})))
	c = lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(discount{c})))
	if r, err := callAll(c, lazetest.Arena()); err != nil || r.price != 800 || r.title.String() != "Dune" {
		t.Errorf("a price of %d and the title %q, %v", r.price, r.title, err)
	}
}

func TestCallAllocatesNothing(t *testing.T) {
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(discount{shop{}})))
	a := lazetest.Arena()
	if n := testing.AllocsPerRun(10, func() {
		a.Reset()
		if _, err := callAll(c, a); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Errorf("a pass allocates %v times", n)
	}
}

// BenchmarkClientCall is a call of a generated client into host code that gives a book.
func BenchmarkClientCall(b *testing.B) {
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(shop{})))
	ctx := context.Background()
	dune := lazetest.Must(lazetest.Arena().NewString("Dune"))
	a := laze.NewArena(make([]byte, 64<<10), 5<<20)
	b.ReportAllocs()
	for b.Loop() {
		a.Reset()
		if _, err := c.Find(ctx, a, dune); err != nil {
			b.Fatal(err)
		}
	}
}
