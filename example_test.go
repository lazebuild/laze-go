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
	var a laze.Arena
	book, err := books.NewBook(&a)
	if err != nil {
		panic(err)
	}
	title, err := a.NewString("Good Omens")
	if err != nil {
		panic(err)
	}
	book.SetTitle(title)

	authors, err := books.NewAuthorList(&a, 2)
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
	var a laze.Arena
	tags := books.BuildStringList(&a)
	defer tags.Discard()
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

// Two fields that are set to one handle share its bytes. Validate refuses such a value, and Copy
// gives each field bytes of its own.
func ExampleCopy() {
	var a, out laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	author, err := books.NewAuthor(&a)
	if err != nil {
		panic(err)
	}
	name, err := a.NewString("Madonna")
	if err != nil {
		panic(err)
	}
	author.SetGivenName(name)
	author.SetFamilyName(name)
	_, err = laze.Validate(&work, author.VALUE())
	fmt.Println(err)

	v, err := laze.Copy(&out, author.VALUE())
	if err != nil {
		panic(err)
	}
	_, err = laze.Validate(&work, v)
	fmt.Println(err)
	// Output:
	// overlap at offset 24
	// <nil>
}

type greeter struct{}

func (greeter) Greet(ctx context.Context, work *laze.Work, in hello.User, out hello.Reply) error {
	greeting, err := out.VIEW.Arena.NewString("Hello, " + in.Name().String())
	if err != nil {
		return err
	}
	out.SetGreeting(greeting)
	return nil
}

// For the interface greeter of a schema, laze gen writes the Go interface Greeter. Host code implements
// it, and NewGreeter returns one that calls any Implementation: this host code, an export of a template
// set, or a wasm guest.
func ExampleImplementation() {
	g, err := hello.NewGreeter(hello.ImplementGreeter(greeter{}))
	if err != nil {
		panic(err)
	}
	var in, out laze.Arena
	user, err := hello.NewUser(&in)
	if err != nil {
		panic(err)
	}
	name, err := in.NewString("Ada")
	if err != nil {
		panic(err)
	}
	user.SetName(name)

	reply, err := hello.NewReply(&out)
	if err != nil {
		panic(err)
	}
	work := laze.Work{Memory: make([]byte, 1<<20)}
	if err := g.Greet(context.Background(), &work, user, reply); err != nil {
		panic(err)
	}
	fmt.Println(reply.Greeting())
	// Output: Hello, Ada
}
