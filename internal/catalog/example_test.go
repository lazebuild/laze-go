package catalog_test

import (
	"context"
	"fmt"

	"laze.build/laze"
	"laze.build/laze/internal/catalog"
)

// Host code is called through its laze.Implementation, as an export of a template set or of a wasm
// guest is. A func adds its result to the arena that its caller gives it.
func ExampleNewCatalog() {
	c, err := catalog.NewCatalog(catalog.ImplementCatalog(shop{}))
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	a := laze.NewArena(make([]byte, 4<<10), 5<<18)

	title, err := a.NewString("Dune")
	if err != nil {
		panic(err)
	}
	book, err := c.Find(ctx, a, title)
	if err != nil {
		panic(err)
	}
	fmt.Println(book.Title(), book.Price())

	n, err := c.Count(ctx, a, catalog.FormatPaper, catalog.ShelfNew, true)
	if err != nil {
		panic(err)
	}
	fmt.Println(n)
	// Output:
	// Dune 9
	// 1
}
