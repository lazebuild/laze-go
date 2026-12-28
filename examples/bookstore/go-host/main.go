// go-host serves bookstore requests, JSON lines on stdin, from each wasm guest named on the
// command line, and writes each guest's result as JSON. The host holds the books, and each guest
// reads them through the interface shelf, which it imports.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"laze.build/laze"
	"laze.build/laze/examples/bookstore/gen/go/bookstore"
	"laze.build/laze/examples/bookstore/wasmhost"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: go-host guest.wasm... < requests.jsonl")
	}
	ctx := context.Background()
	b, err := newBooks()
	if err != nil {
		log.Fatal(err)
	}
	shelf := bookstore.ImplementShelf(b)
	type guest struct {
		name  string
		store bookstore.Bookstore
	}
	var guests []guest
	for _, p := range os.Args[1:] {
		in, err := instantiate(ctx, p, shelf)
		if err != nil {
			log.Fatal(err)
		}
		defer in.Close(ctx)
		export, err := in.Export(bookstore.InterfaceBookstore)
		if err != nil {
			log.Fatalf("%s: %v", p, err)
		}
		store, err := bookstore.NewBookstore(export)
		if err != nil {
			log.Fatalf("%s: %v", p, err)
		}
		guests = append(guests, guest{filepath.Base(p), store})
	}
	rules, err := lazeprogram.NewRules(bookstore.TypeGetBookRequest)
	if err != nil {
		log.Fatal(err)
	}

	// A request takes at most 1 MiB for its value, 1 MiB for its result and 1 MiB for the work on them, also
	// a hostile one.
	work := laze.Work{Memory: make([]byte, 1<<20)}
	a, out := laze.MakeArena(nil, 1<<20), laze.MakeArena(nil, 1<<20)
	var c lazejson.Codec
	var text []byte
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		a.Reset()
		v, err := c.Unmarshal(bookstore.TypeGetBookRequest, in.Bytes(), &a)
		if err != nil {
			log.Fatalf("%s: %v", in.Bytes(), err)
		}
		var limit laze.Limit
		violated := false
		for x, err := range rules.Check(&work, v) {
			switch {
			case errors.As(err, &limit):
				fmt.Printf("%s -> %v\n", in.Bytes(), err)
			case err != nil:
				log.Fatalf("%s: %v", in.Bytes(), err)
			default:
				fmt.Printf("%s -> %s\n", in.Bytes(), x.Message)
			}
			violated = true
			break
		}
		if violated {
			continue
		}
		for _, g := range guests {
			out.Reset()
			res, err := bookstore.NewGetBookResult(&out)
			if err != nil {
				log.Fatal(err)
			}
			if err := g.store.GetBook(ctx, &work, bookstore.GetBookRequest{VIEW: v.View}, res); err != nil {
				log.Fatalf("%s: %v", g.name, err)
			}
			if text, err = c.MarshalAppend(text[:0], &work, res.VALUE()); err != nil {
				log.Fatal(err)
			}
			fmt.Printf("%s -> %s: %s\n", in.Bytes(), g.name, text)
		}
	}
	if err := in.Err(); err != nil {
		log.Fatal(err)
	}
}

func instantiate(ctx context.Context, path string, shelf laze.Implementation) (*wasmhost.Instance, error) {
	wasm, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	in, err := wasmhost.Instantiate(ctx, wasm, shelf)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return in, nil
}

// books is the host's books, which the guests read through the shelf.
type books struct{ all []bookstore.Book }

func (b books) Find(_ context.Context, _ *laze.Work, in []byte, out bookstore.BookOption) error {
	for _, book := range b.all {
		if string(book.Path().Bytes()) == string(in) {
			return laze.CopyAt(out.Init().VIEW, book.VALUE())
		}
	}
	return nil
}

// newBooks returns the host's one book. Each string and list is allocated in the book's arena,
// then set.
func newBooks() (books, error) {
	a := new(laze.Arena)
	b, err := bookstore.NewBook(a)
	if err != nil {
		return books{}, err
	}
	path, err := a.NewString("publishers/lazebuild/books/good-omens")
	if err != nil {
		return books{}, err
	}
	b.SetPath(path)
	isbn, err := a.NewString("978-0060853983")
	if err != nil {
		return books{}, err
	}
	isbns, err := bookstore.NewStringList(a, 1)
	if err != nil {
		return books{}, err
	}
	isbns.Set(0, isbn)
	b.SetIsbn(isbns)
	b.SetPrice(1099)
	b.SetPublished(true)
	b.SetEdition(1)
	names := [][2]string{{"Terry", "Pratchett"}, {"Neil", "Gaiman"}}
	authors, err := bookstore.NewAuthorList(a, uint32(len(names)))
	if err != nil {
		return books{}, err
	}
	for i, name := range names {
		given, err := a.NewString(name[0])
		if err != nil {
			return books{}, err
		}
		family, err := a.NewString(name[1])
		if err != nil {
			return books{}, err
		}
		au := authors.At(uint32(i))
		au.SetGivenName(given)
		au.SetFamilyName(family)
	}
	b.SetAuthor(authors)
	return books{[]bookstore.Book{b}}, nil
}
