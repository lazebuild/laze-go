// go-guest is a guest of the world guest: it serves bookstore from the books of the host's shelf,
// and denies the books of a restricted publisher.
package main

import (
	"context"
	"strings"

	"laze.build/laze"
	"laze.build/laze/examples/bookstore/gen/go/bookstore"
)

func init() { exportGuest(store{}) }

func main() {}

// shelf is the client of the host's shelf, bound once.
var shelf = func() *bookstore.ShelfClient {
	c, err := bookstore.NewShelfClient(importShelf)
	if err != nil {
		panic(err)
	}
	return c
}()

type store struct{}

func (store) GetBook(ctx context.Context, a *laze.Arena, request bookstore.GetBookRequest, out bookstore.GetBookResult) error {
	path := request.Path()
	if strings.HasPrefix(path.String(), "publishers/restricted/") {
		return fail(a, out, bookstore.CodePermissionDenied, "no access to "+path.String())
	}
	// In an arena of its own, as the book is copied into the result.
	var found laze.Arena
	book, err := shelf.Find(ctx, &found, path.Bytes())
	if err != nil {
		return err
	}
	b, ok := book.Get()
	if !ok {
		return fail(a, out, bookstore.CodeNotFound, path.String()+" not found")
	}
	return laze.CopyAt(out.SetOk().VIEW, b.VALUE())
}

// fail makes out the error of code and message, which it allocates in a.
func fail(a *laze.Arena, out bookstore.GetBookResult, code bookstore.Code, message string) error {
	m, err := a.NewString(message)
	if err != nil {
		return err
	}
	e := out.SetError()
	e.SetCode(code)
	e.SetMessage(m)
	return nil
}
