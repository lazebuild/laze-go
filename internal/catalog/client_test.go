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

func (shop) Find(_ context.Context, title []byte, out catalog.Book) error {
	if string(title) != "Dune" {
		return errors.New("no such book")
	}
	s, err := out.VIEW.Arena.NewString("Dune")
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

func (shop) Blurb(_ context.Context, _ catalog.Book, text lazehtml.Html, a *laze.Arena) (lazehtml.HtmlRef, error) {
	l, err := a.NewBytes(text.Bytes())
	return lazehtml.TrustHtmlRef(laze.String(l)), err
}

func (shop) Cover(_ context.Context, data []byte, a *laze.Arena) (catalog.Uint8List, error) {
	l, err := a.NewBytes(data)
	return catalog.Uint8List{L: l}, err
}

// Title copies the book's title into a, as the book is in the arena of the call's arguments.
func (shop) Title(_ context.Context, book catalog.Book, a *laze.Arena) (laze.String, error) {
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
	var out, held laze.Arena
	call := &laze.Call{Out: &out}

	// A result in memory lives in the call's Out: copy it to keep it past the next call.
	book, err := client.Find(ctx, []byte("Dune"), call)
	if err != nil || book.Title().String() != "Dune" || book.Price() != 9 {
		t.Fatalf("Find: %v", err)
	}
	moved, err := laze.Copy(&held, book.VALUE())
	if err != nil {
		t.Fatal(err)
	}
	book = catalog.Book{VIEW: moved.View}
	if p, err := client.Price(ctx, book, call); p != 900 || err != nil {
		t.Errorf("Price: %d, %v", p, err)
	}
	if s, err := client.Title(ctx, book, call); err != nil || s.String() != "Dune" {
		t.Errorf("Title: %v", err)
	}
	if h, err := client.Blurb(ctx, book, lazehtml.TrustHtml([]byte("<i>Dune</i>")), call); err != nil || h.String() != "<i>Dune</i>" {
		t.Errorf("Blurb: %v", err)
	}
	if n, err := client.Count(ctx, catalog.FormatPaper, catalog.ShelfNew, true, call); n != 1 || err != nil {
		t.Errorf("Count: %d, %v", n, err)
	}
	if n, err := client.Count(ctx, catalog.FormatEbook, catalog.ShelfNew, true, call); n != 0 || err != nil {
		t.Errorf("Count: %d, %v", n, err)
	}
	if b, err := client.Cover(ctx, []byte{1, 2}, call); err != nil || !bytes.Equal(b, []byte{1, 2}) {
		t.Errorf("Cover: %v, %v", b, err)
	}
	if err := client.Restock(ctx, call); err != nil {
		t.Errorf("Restock: %v", err)
	}
	if s, err := client.Name(ctx, call); err != nil || s.String() != "Books" {
		t.Errorf("Name: %v", err)
	}
	if _, err := client.Find(ctx, []byte("Emma"), call); err == nil || err.Error() != "no such book" {
		t.Errorf("Find of a missing book: %v", err)
	}

	// A result with no room in the call's Out fails too_large.
	full := laze.MakeArena(nil, laze.Reserved)
	if _, err := client.Find(ctx, []byte("Dune"), &laze.Call{Out: &full}); !errors.Is(err, laze.ErrTooLarge) || err.Error() != "too_large" {
		t.Errorf("Find with no room: %v", err)
	}

	// A value argument that is not a book fails, as the implementation validates it.
	bad := laze.MakeArena(bytes.Repeat([]byte{0xff}, 32), 32)
	var e *laze.CallError
	if _, err := client.Price(ctx, catalog.Book{VIEW: laze.View{Arena: &bad, Offset: 8}}, call); !errors.As(err, &e) || e.Code != "call_failed" {
		t.Errorf("Price of a bad book: %v", err)
	}
	if _, err := laze.Validate(new(laze.Arena), book.VALUE()); err != nil {
		t.Error(err)
	}
}

func TestWarmCallAllocatesNothing(t *testing.T) {
	ctx := context.Background()
	client, err := catalog.NewCatalogClient(catalog.ImplementCatalog(shop{}))
	if err != nil {
		t.Fatal(err)
	}
	var out, held laze.Arena
	call := &laze.Call{Out: &out}
	book, err := client.Find(ctx, []byte("Dune"), call)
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
		for _, err := range []error{
			first(client.Find(ctx, title, call)),
			first(client.Price(ctx, book, call)),
			first(client.Title(ctx, book, call)),
			first(client.Blurb(ctx, book, lazehtml.TrustHtml(text), call)),
			first(client.Count(ctx, catalog.FormatPaper, catalog.ShelfNew, true, call)),
			first(client.Cover(ctx, cover, call)),
			first(client.Name(ctx, call)),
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
