package catalog_test

import (
	"context"
	"fmt"

	"laze.build/laze"
	"laze.build/laze/internal/catalog"
)

// A client calls host code through its laze.Implementation, as it would call a template set's
// export or a wasm guest's. A result in memory is a view in the call's Out.
func ExampleCatalogClient() {
	client, err := catalog.NewCatalogClient(catalog.ImplementCatalog(shop{}))
	if err != nil {
		panic(err)
	}
	var out laze.Arena
	call := &laze.Call{Out: &out}
	ctx := context.Background()

	book, err := client.Find(ctx, []byte("Dune"), call)
	if err != nil {
		panic(err)
	}
	fmt.Println(book.Title(), book.Price())

	n, err := client.Count(ctx, catalog.FormatPaper, catalog.ShelfNew, true, call)
	if err != nil {
		panic(err)
	}
	fmt.Println(n)

	_, err = client.Find(ctx, []byte("Emma"), call)
	fmt.Println(err)
	// Output:
	// Dune 9
	// 1
	// no such book
}
