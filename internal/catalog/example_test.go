package catalog_test

import (
	"context"
	"fmt"

	"laze.build/laze"
	"laze.build/laze/internal/catalog"
)

// Host code is called through its laze.Implementation, as an export of a template set or of a wasm
// guest is. A func reads its in and writes its out, which the caller allocates.
func ExampleNewCatalog() {
	c, err := catalog.NewCatalog(catalog.ImplementCatalog(shop{}))
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	var a laze.Arena   // the results
	var work laze.Work // what the calls work in

	book, err := catalog.NewBook(&a)
	if err != nil {
		panic(err)
	}
	if err := c.Find(ctx, &work, []byte("Dune"), book); err != nil {
		panic(err)
	}
	fmt.Println(book.Title(), book.Price())

	count, err := catalog.NewUint32Box(&a)
	if err != nil {
		panic(err)
	}
	in := catalog.CatalogCountInput{Format: catalog.FormatPaper, Shelf: catalog.ShelfNew, InStock: true}
	if err := c.Count(ctx, &work, in, count); err != nil {
		panic(err)
	}
	fmt.Println(count.Get())
	// Output:
	// Dune 9
	// 1
}
