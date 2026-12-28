package catalog_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/catalog"
	"laze.build/laze/lazehtml"
)

// shop is a shop of one book, "Dune" at 9.
type shop struct{}

func (shop) Find(_ context.Context, a *laze.Arena, title []byte, out catalog.Book) error {
	if string(title) != "Dune" {
		return errors.New("no such book")
	}
	s, err := a.NewString("Dune")
	if err != nil {
		return err
	}
	out.SetTitle(s)
	out.SetPrice(9)
	return nil
}

func (shop) Count(_ context.Context, format catalog.Format, shelf catalog.Shelf, inStock bool) (uint32, error) {
	if format == catalog.FormatPaper && shelf&catalog.ShelfNew != 0 && inStock {
		return 1, nil
	}
	return 0, nil
}

func (shop) Price(_ context.Context, book catalog.Book) (uint64, error) {
	return uint64(book.Price()) * 100, nil
}

func (shop) Blurb(_ context.Context, a *laze.Arena, _ catalog.Book, text lazehtml.Html) (lazehtml.HtmlRef, error) {
	l, err := a.NewBytes(text.Bytes())
	return lazehtml.TrustHtmlRef(laze.String(l)), err
}

func (shop) Cover(_ context.Context, a *laze.Arena, data []byte) (catalog.Uint8List, error) {
	l, err := a.NewBytes(data)
	return catalog.Uint8List{L: l}, err
}

// Title copies the book's title into a, as the book is in the arena of the call's arguments.
func (shop) Title(_ context.Context, a *laze.Arena, book catalog.Book) (laze.String, error) {
	l, err := a.NewBytes(book.Title().Bytes())
	return laze.String(l), err
}

func (shop) Restock(context.Context) error { return nil }

func (shop) Name(_ context.Context, a *laze.Arena) (laze.String, error) {
	return a.NewString("Books")
}

func TestClientCallsHostCode(t *testing.T) {
	ctx := context.Background()
	client, err := catalog.NewCatalogClient(catalog.ImplementCatalog(shop{}))
	if err != nil {
		t.Fatal(err)
	}
	var out laze.Arena

	book, err := client.Find(ctx, &out, []byte("Dune"))
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if p, err := client.Price(ctx, &out, book); p != 900 || err != nil {
		t.Errorf("Price: %d, %v", p, err)
	}
	title, err := client.Title(ctx, &out, book)
	if err != nil {
		t.Errorf("Title: %v", err)
	}
	blurb, err := client.Blurb(ctx, &out, book, lazehtml.TrustHtml([]byte("<i>Dune</i>")))
	if err != nil {
		t.Errorf("Blurb: %v", err)
	}
	if n, err := client.Count(ctx, &out, catalog.FormatPaper, catalog.ShelfNew, true); n != 1 || err != nil {
		t.Errorf("Count: %d, %v", n, err)
	}
	if n, err := client.Count(ctx, &out, catalog.FormatEbook, catalog.ShelfNew, true); n != 0 || err != nil {
		t.Errorf("Count: %d, %v", n, err)
	}
	if b, err := client.Cover(ctx, &out, []byte{1, 2}); err != nil || !bytes.Equal(b, []byte{1, 2}) {
		t.Errorf("Cover: %v, %v", b, err)
	}
	if err := client.Restock(ctx, &out); err != nil {
		t.Errorf("Restock: %v", err)
	}
	name, err := client.Name(ctx, &out)
	if err != nil {
		t.Errorf("Name: %v", err)
	}
	n := out.Len()
	if _, err := client.Find(ctx, &out, []byte("Emma")); err == nil || err.Error() != "no such book" || out.Len() != n {
		t.Errorf("Find of a missing book: %v, and %d bytes, want %d", err, out.Len(), n)
	}
	// The arena holds the results of all the calls.
	if book.Title().String() != "Dune" || book.Price() != 9 || title.String() != "Dune" || blurb.String() != "<i>Dune</i>" || name.String() != "Books" {
		t.Errorf("the results are %q at %d, %q, %q and %q", book.Title(), book.Price(), title, blurb, name)
	}

	// A value argument that is not a book fails, as the implementation validates it.
	bad := laze.MakeArena(bytes.Repeat([]byte{0xff}, 32), 32)
	var e *laze.CallError
	if _, err := client.Price(ctx, &out, catalog.Book{VIEW: laze.View{Arena: &bad, Offset: 8}}); !errors.As(err, &e) || e.Code != "call_failed" {
		t.Errorf("Price of a bad book: %v", err)
	}
	if _, err := laze.Validate(new(laze.Arena), book.VALUE()); err != nil {
		t.Error(err)
	}
}

// relay is host code that asks another catalog, in the arena of its own call.
type relay struct {
	shop
	next *catalog.CatalogClient
}

func (r relay) Title(ctx context.Context, a *laze.Arena, book catalog.Book) (laze.String, error) {
	if _, err := r.next.Price(ctx, a, book); err != nil {
		return laze.String{}, err
	}
	return r.next.Title(ctx, a, book)
}

// Calls that host code makes, their arguments and their results share one arena, which grows while they
// run.
func TestCallsShareAnArena(t *testing.T) {
	ctx := context.Background()
	next, err := catalog.NewCatalogClient(catalog.ImplementCatalog(shop{}))
	if err != nil {
		t.Fatal(err)
	}
	client, err := catalog.NewCatalogClient(catalog.ImplementCatalog(relay{next: next}))
	if err != nil {
		t.Fatal(err)
	}
	var a laze.Arena
	book, err := client.Find(ctx, &a, []byte("Dune"))
	if err != nil {
		t.Fatal(err)
	}
	n := a.Len()
	for i := range 1000 {
		if title, err := client.Title(ctx, &a, book); err != nil || title.String() != "Dune" {
			t.Fatalf("title %d is %q, %v", i, title, err)
		}
	}
	if n := testing.AllocsPerRun(10, func() {
		a.Truncate(n)
		client.Title(ctx, &a, book)
	}); n != 0 {
		t.Errorf("a warm call allocates %v times", n)
	}
}

func TestWarmCallAllocatesNothing(t *testing.T) {
	ctx := context.Background()
	client, err := catalog.NewCatalogClient(catalog.ImplementCatalog(shop{}))
	if err != nil {
		t.Fatal(err)
	}
	var out, held laze.Arena
	book, err := client.Find(ctx, &out, []byte("Dune"))
	if err != nil {
		t.Fatal(err)
	}
	moved, err := laze.Copy(&held, book.VALUE())
	if err != nil {
		t.Fatal(err)
	}
	book = catalog.Book{VIEW: moved.View}
	title, text, cover := []byte("Dune"), []byte("<i>Dune</i>"), []byte{1, 2}
	pass := func() {
		out.Reset()
		for _, err := range []error{
			first(client.Find(ctx, &out, title)),
			first(client.Price(ctx, &out, book)),
			first(client.Title(ctx, &out, book)),
			first(client.Blurb(ctx, &out, book, lazehtml.TrustHtml(text))),
			first(client.Count(ctx, &out, catalog.FormatPaper, catalog.ShelfNew, true)),
			first(client.Cover(ctx, &out, cover)),
			first(client.Name(ctx, &out)),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := testing.AllocsPerRun(10, pass); n != 0 {
		t.Errorf("a warm pass allocates %v times", n)
	}
}

func first[T any](_ T, err error) error { return err }
