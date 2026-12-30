package laze_test

import (
	"context"
	"fmt"
	"strings"

	"laze.build/laze"
	"laze.build/laze/examples/books/gen/books"
	"laze.build/laze/examples/hello/gen/hello"
)

//go:generate go run laze.build/laze/cmd/laze gen -t templates/go -D importPath=laze.build/laze/examples/books/gen -o examples/books/gen examples/books/schema.json

// A value is written in two steps: allocate what a field points to, then set the field. The package
// books is the code that laze gen writes for examples/books/schema.json.
func ExampleArena() {
	a := laze.NewArena(make([]byte, 4<<10), 0)
	book, err := books.NewBook(a)
	if err != nil {
		panic(err)
	}
	title, err := a.NewString("Good Omens")
	if err != nil {
		panic(err)
	}
	book.SetTitle(title)

	authors, err := books.NewAuthorList(a, 2)
	if err != nil {
		panic(err)
	}
	for i, name := range []string{"Pratchett", "Gaiman"} {
		s, err := a.NewString(name)
		if err != nil {
			panic(err)
		}
		authors.At(uint32(i)).SetFamilyName(s)
	}
	book.SetAuthors(authors)

	fmt.Println(book.Title())
	for _, author := range book.Authors().All() {
		fmt.Println(author.FamilyName())
	}
	// Output:
	// Good Omens
	// Pratchett
	// Gaiman
}

// A builder makes a list of a length that is not known yet.
func ExampleBuilder() {
	a := laze.NewArena(make([]byte, 4<<10), 0)
	tags := books.BuildStringList(a)
	for _, tag := range strings.Fields("fantasy comedy") {
		s, err := a.NewString(tag)
		if err != nil {
			panic(err)
		}
		if err := tags.Append(s); err != nil {
			panic(err)
		}
	}
	list, err := tags.Finish()
	if err != nil {
		panic(err)
	}
	for i, tag := range list.All() {
		fmt.Println(i, tag)
	}
	// Output:
	// 0 fantasy
	// 1 comedy
}

// Two fields that are set to one handle share its bytes. Validate refuses such a value, and CopyAt
// gives each field bytes of its own.
func ExampleCopyAt() {
	a := laze.NewArena(make([]byte, 4<<10), 0)
	author, err := books.NewAuthor(a)
	if err != nil {
		panic(err)
	}
	name, err := a.NewString("Madonna")
	if err != nil {
		panic(err)
	}
	author.SetGivenName(name)
	author.SetFamilyName(name)
	err = laze.Validate(a, author.VALUE())
	fmt.Println(err)

	whole, err := books.NewAuthor(a)
	if err != nil {
		panic(err)
	}
	if err := laze.CopyAt(whole.VIEW, author.VALUE()); err != nil {
		panic(err)
	}
	err = laze.Validate(a, whole.VALUE())
	fmt.Println(err)
	// Output:
	// overlap at offset 24
	// <nil>
}

type greeter struct{}

func (greeter) Greet(ctx context.Context, a *laze.Arena, user hello.User) (hello.Reply, error) {
	greeting, err := a.NewString("Hello, " + user.Name().String())
	if err != nil {
		return hello.Reply{}, err
	}
	reply, err := hello.NewReply(a)
	if err != nil {
		return hello.Reply{}, err
	}
	reply.SetGreeting(greeting)
	return reply, nil
}

// For the interface greeter of a schema, laze gen writes the Go interface Greeter. Host code implements
// it, and NewGreeter returns one that calls any Implementation: this host code, an export of a template
// set, or a wasm guest.
func ExampleImplementation() {
	g, err := hello.NewGreeter(hello.ImplementGreeter(greeter{}))
	if err != nil {
		panic(err)
	}
	a := laze.NewArena(make([]byte, 4<<10), 0)
	user, err := hello.NewUser(a)
	if err != nil {
		panic(err)
	}
	name, err := a.NewString("Ada")
	if err != nil {
		panic(err)
	}
	user.SetName(name)

	reply, err := g.Greet(context.Background(), a, user)
	if err != nil {
		panic(err)
	}
	fmt.Println(reply.Greeting())
	// Output: Hello, Ada
}
