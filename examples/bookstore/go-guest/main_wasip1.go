// go-guest is a guest of the world guest: it serves bookstore from the books of the host's shelf,
// and denies the books of a restricted publisher.
package main

import (
	"context"
	"strings"

	"laze.build/laze"
	"laze.build/laze/examples/bookstore/gen/go/bookstore"
)

var memory [1 << 20]byte

// All the memory and all the steps that a call may take.
func init() { exportGuest(memory[:], 65<<20, store{}) }

func main() {}

// shelf is the host's shelf, bound once.
var shelf = func() bookstore.Shelf {
	s, err := bookstore.NewShelf(importShelf)
	if err != nil {
		panic(err)
	}
	return s
}()

type store struct{}

func (store) GetBook(ctx context.Context, a *laze.Arena, request bookstore.GetBookRequest) (bookstore.GetBookResult, error) {
	path := request.Path()
	if strings.HasPrefix(path.String(), "publishers/restricted/") {
		return fail(a, bookstore.CodePermissionDenied, "no access to "+path.String())
	}
	found, err := shelf.Find(ctx, a, path)
	if err != nil {
		return bookstore.GetBookResult{}, err
	}
	book, ok := found.Get()
	if !ok {
		return fail(a, bookstore.CodeNotFound, path.String()+" not found")
	}
	result, err := bookstore.NewGetBookResult(a)
	if err != nil {
		return result, err
	}
	return result, laze.CopyAt(result.SetOk().VIEW, book.VALUE())
}

// fail returns the error of code and message.
func fail(a *laze.Arena, code bookstore.Code, message string) (bookstore.GetBookResult, error) {
	result, err := bookstore.NewGetBookResult(a)
	if err != nil {
		return result, err
	}
	m, err := a.NewString(message)
	if err != nil {
		return result, err
	}
	e := result.SetError()
	e.SetCode(code)
	e.SetMessage(m)
	return result, nil
}
