// go-guest is a guest of the world guest: it serves bookstore from the books of the host's shelf,
// and denies the books of a restricted publisher.
package main

import (
	"context"
	"strings"

	"laze.build/laze"
	"laze.build/laze/examples/bookstore/gen/go/bookstore"
)

// memory is all that a call runs in.
var memory [1 << 20]byte

func init() { exportGuest(memory[:], store{}) }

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

func (store) GetBook(ctx context.Context, work *laze.Work, in bookstore.GetBookRequest, out bookstore.GetBookResult) error {
	path := in.Path()
	if strings.HasPrefix(path.String(), "publishers/restricted/") {
		return fail(out, bookstore.CodePermissionDenied, "no access to "+path.String())
	}
	// In an arena of its own, as the book is copied into the result.
	found, err := work.Arena(16 << 10)
	if err != nil {
		return err
	}
	book, err := bookstore.NewBookOption(found)
	if err != nil {
		return err
	}
	if err := shelf.Find(ctx, work, path.Bytes(), book); err != nil {
		return err
	}
	b, ok := book.Get()
	if !ok {
		return fail(out, bookstore.CodeNotFound, path.String()+" not found")
	}
	return laze.CopyAt(out.SetOk().VIEW, b.VALUE())
}

// fail makes out the error of code and message.
func fail(out bookstore.GetBookResult, code bookstore.Code, message string) error {
	m, err := out.VIEW.Arena.NewString(message)
	if err != nil {
		return err
	}
	e := out.SetError()
	e.SetCode(code)
	e.SetMessage(m)
	return nil
}
