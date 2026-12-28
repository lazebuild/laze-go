package catalog_test

import (
	"context"
	"fmt"

	"laze.build/laze"
	"laze.build/laze/internal/catalog"
)

// A client calls host code through its laze.Implementation, as it would call a template set's
// export or a wasm guest's. A result in memory is a view in the arena that the call takes.
func ExampleCatalogClient() {
	client, err := catalog.NewCatalogClient(catalog.ImplementCatalog(shop{}))
	if err != nil {
		panic(err)
	}
	var out laze.Arena
	ctx := context.Background()

	book, err := client.Find(ctx, &out, []byte("Dune"))
	if err != nil {
		panic(err)
	}
	fmt.Println(book.Title(), book.Price())

	n, err := client.Count(ctx, &out, catalog.FormatPaper, catalog.ShelfNew, true)
	if err != nil {
		panic(err)
	}
	fmt.Println(n)

	_, err = client.Find(ctx, &out, []byte("Emma"))
	fmt.Println(err)
	// Output:
	// Dune 9
	// 1
	// no such book
}
