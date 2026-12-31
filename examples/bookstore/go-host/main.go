// go-host serves bookstore requests, JSON lines on stdin, from each wasm guest named on the
// command line, and writes each guest's result as JSON. The host holds the books, and each guest
// reads them through the interface shelf, which it imports.
package main

import (
	"bufio"
	"bytes"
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
	packages, err := lazeprogram.Load(&bookstore.Compiled)
	if err != nil {
		log.Fatal(err)
	}
	rules := packages.Rules(bookstore.TypeGetBookRequest)

	// A request takes at most 1 MiB and 2^20 steps, and 2^6 more for each byte, also a hostile one.
	a := laze.NewArena(make([]byte, 1<<20), 65<<20)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		a.Reset()
		request, err := lazejson.Unmarshal[bookstore.GetBookRequest](a, bytes.NewReader(in.Bytes()))
		if err != nil {
			log.Fatalf("%s: %v", in.Bytes(), err)
		}
		violated := false
		for x, err := range rules.Check(a, request) {
			switch {
			case errors.Is(err, laze.ErrCostLimit):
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
			start := a.Len()
			res, err := g.store.GetBook(ctx, a, request)
			if err != nil {
				log.Fatalf("%s: %v", g.name, err)
			}
			fmt.Printf("%s -> %s: ", in.Bytes(), g.name)
			if err := lazejson.Marshal(os.Stdout, a, res); err != nil {
				log.Fatal(err)
			}
			fmt.Println()
			a.Truncate(start)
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

func (b books) Find(_ context.Context, a *laze.Arena, path laze.String) (bookstore.BookOption, error) {
	found, err := bookstore.NewBookOption(a)
	if err != nil {
		return found, err
	}
	for _, book := range b.all {
		if book.Path().Compare(path) == 0 {
			return found, laze.CopyAt(found.Init(), book)
		}
	}
	return found, nil
}

// newBooks returns the host's one book. Each string and list is allocated in the book's arena,
// then set.
func newBooks() (books, error) {
	a := laze.NewArena(make([]byte, 1<<10), 0)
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
