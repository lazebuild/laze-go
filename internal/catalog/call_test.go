package catalog_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/catalog"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazehtml"
)

// shop is a shop of one book, "Dune" at 9.
type shop struct{}

func (shop) Find(_ context.Context, _ *laze.Work, in []byte, out catalog.Book) error {
	if string(in) != "Dune" {
		return errors.New("no such book")
	}
	title, err := out.VIEW.Arena.NewString("Dune")
	if err != nil {
		return err
	}
	out.SetTitle(title)
	out.SetPrice(9)
	return nil
}

func (shop) Count(_ context.Context, _ *laze.Work, in catalog.CatalogCountInput, out catalog.Uint32Box) error {
	if in.Format == catalog.FormatPaper && in.Shelf&catalog.ShelfNew != 0 && in.InStock {
		out.Set(1)
	}
	return nil
}

func (shop) Price(_ context.Context, _ *laze.Work, in catalog.Book, out catalog.Uint64Box) error {
	out.Set(uint64(in.Price()) * 100)
	return nil
}

func (shop) Blurb(_ context.Context, _ *laze.Work, in catalog.CatalogBlurbInput, out catalog.HtmlHtmlBox) error {
	text, err := out.VIEW.Arena.NewBytes(in.Out.Bytes())
	if err != nil {
		return err
	}
	out.Set(lazehtml.TrustHtmlRef(laze.String(text)))
	return nil
}

func (shop) Cover(_ context.Context, _ *laze.Work, in []byte, out catalog.Uint8ListBox) error {
	data, err := out.VIEW.Arena.NewBytes(in)
	if err != nil {
		return err
	}
	out.Set(catalog.Uint8List{L: data})
	return nil
}

// Title copies the book's title, as the book may be in another arena than the result.
func (shop) Title(_ context.Context, _ *laze.Work, in catalog.Book, out catalog.StringBox) error {
	title, err := out.VIEW.Arena.NewBytes(in.Title().Bytes())
	if err != nil {
		return err
	}
	out.Set(laze.String(title))
	return nil
}

func (shop) Restock(context.Context, *laze.Work) error { return nil }

func (shop) Name(_ context.Context, _ *laze.Work, out catalog.StringBox) error {
	name, err := out.VIEW.Arena.NewString("Books")
	if err != nil {
		return err
	}
	out.Set(name)
	return nil
}

// results holds a result of each func.
type results struct {
	book        catalog.Book
	count       catalog.Uint32Box
	price       catalog.Uint64Box
	blurb       catalog.HtmlHtmlBox
	cover       catalog.Uint8ListBox
	title, name catalog.StringBox
}

func newResults(a *laze.Arena) results {
	return results{
		lazetest.Must(catalog.NewBook(a)), lazetest.Must(catalog.NewUint32Box(a)), lazetest.Must(catalog.NewUint64Box(a)),
		lazetest.Must(catalog.NewHtmlHtmlBox(a)), lazetest.Must(catalog.NewUint8ListBox(a)),
		lazetest.Must(catalog.NewStringBox(a)), lazetest.Must(catalog.NewStringBox(a)),
	}
}

var dune, blurb, cover = []byte("Dune"), []byte("<i>Dune</i>"), []byte{1, 2}

// callAll calls each func of c, those that take a book with the one that Find gives.
func callAll(c catalog.Catalog, work *laze.Work, out results) error {
	ctx := context.Background()
	for _, err := range [...]error{
		c.Find(ctx, work, dune, out.book),
		c.Count(ctx, work, catalog.CatalogCountInput{Format: catalog.FormatPaper, Shelf: catalog.ShelfNew, InStock: true}, out.count),
		c.Price(ctx, work, out.book, out.price),
		c.Blurb(ctx, work, catalog.CatalogBlurbInput{Book: out.book, Out: lazehtml.TrustHtml(blurb)}, out.blurb),
		c.Cover(ctx, work, cover, out.cover),
		c.Title(ctx, work, out.book, out.title),
		c.Restock(ctx, work),
		c.Name(ctx, work, out.name),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}

func TestCallsHostCode(t *testing.T) {
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(shop{})))
	var a laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	out := newResults(&a)
	for range 2 {
		if err := callAll(c, &work, out); err != nil {
			t.Fatal(err)
		}
	}
	if out.book.Title().String() != "Dune" || out.book.Price() != 9 || out.count.Get() != 1 || out.price.Get() != 900 ||
		out.blurb.Get().String() != "<i>Dune</i>" || !bytes.Equal(out.cover.Get().Bytes(), cover) ||
		out.title.Get().String() != "Dune" || out.name.Get().String() != "Books" {
		t.Errorf("the results are %q at %d, %d, %d, %q, %v, %q and %q", out.book.Title(), out.book.Price(), out.count.Get(),
			out.price.Get(), out.blurb.Get(), out.cover.Get().Bytes(), out.title.Get(), out.name.Get())
	}

	ctx := context.Background()
	if err := c.Find(ctx, &work, []byte("Emma"), out.book); err == nil || err.Error() != "no such book" {
		t.Errorf("Find of a missing book: %v", err)
	}
	// A value argument that is not a book fails, as the implementation validates it.
	bad := laze.MakeArena(bytes.Repeat([]byte{0xff}, 32), 32)
	var e *laze.CallError
	if err := c.Price(ctx, &work, catalog.Book{VIEW: laze.View{Arena: &bad, Offset: 8}}, out.price); !errors.As(err, &e) || e.Code != "call_failed" {
		t.Errorf("Price of a bad book: %v", err)
	}
}

// discount is host code that calls the catalog it wraps, in the Work it was given.
type discount struct{ catalog.Catalog }

func (d discount) Price(ctx context.Context, work *laze.Work, in catalog.Book, out catalog.Uint64Box) error {
	if err := d.Catalog.Price(ctx, work, in, out); err != nil {
		return err
	}
	out.Set(out.Get() - 100)
	return nil
}

func TestCatalogWrapsAnother(t *testing.T) {
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(shop{})))
	c = lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(discount{c})))
	var out laze.Arena
	r := newResults(&out)
	if err := callAll(c, &laze.Work{Memory: make([]byte, 1<<20)}, r); err != nil || r.price.Get() != 800 || r.title.Get().String() != "Dune" {
		t.Errorf("a price of %d and the title %q, %v", r.price.Get(), r.title.Get(), err)
	}
}

func TestWarmCallAllocatesNothing(t *testing.T) {
	c := lazetest.Must(catalog.NewCatalog(catalog.ImplementCatalog(discount{shop{}})))
	var out laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	if n := testing.AllocsPerRun(10, func() {
		out.Reset()
		if err := callAll(c, &work, newResults(&out)); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Errorf("a warm pass allocates %v times", n)
	}
}
