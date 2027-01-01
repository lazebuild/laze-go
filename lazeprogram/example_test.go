package lazeprogram_test

import (
	"context"
	"fmt"
	"os"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/examples/pages/gen/pages"
	"laze.build/laze/lazehtml"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// The schema gives a user's name the rules "required" and "maxLength(32)".
func ExampleRules_Check() {
	packages, err := lazeprogram.Load(&hello.Compiled) // once, shared by goroutines
	if err != nil {
		panic(err)
	}
	rules := packages.Rules(hello.TypeUser)
	a := laze.NewArena(make([]byte, 64<<10), 5<<20)
	user, err := hello.NewUser(a)
	if err != nil {
		panic(err)
	}
	for violation, err := range rules.Check(a, user) {
		if err != nil {
			panic(err)
		}
		fmt.Printf("%s: %s\n", violation.Path(), violation.Message)
	}
	// Output: /name: value is required
}

// A template set renders a reply as HTML. An application usually compiles its set ahead of time,
// with laze compile, and loads the file.
func ExampleInstantiate() {
	file, _, err := lazeschema.CompileSet(lazeschema.HTML, &pages.Compiled, []lazeschema.Source{{
		Label: "home.tmpl",
		Text:  "{% define home %}<h1>{{ reply.greeting }}</h1>{% end %}",
	}})
	if err != nil {
		panic(err)
	}
	packages, err := lazeprogram.Load(&pages.Compiled)
	if err != nil {
		panic(err)
	}
	set, err := packages.LoadSet(file)
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	instance, err := lazeprogram.Instantiate(ctx, new(laze.Arena), set) // the set imports no values
	if err != nil {
		panic(err)
	}
	export, _ := instance.Export("pages")
	site, err := pages.NewPages(export)
	if err != nil {
		panic(err)
	}

	a := laze.NewArena(make([]byte, 64<<10), 5<<20)
	reply, err := hello.NewReply(a)
	if err != nil {
		panic(err)
	}
	greeting, err := a.NewString("Hello, <Ada>")
	if err != nil {
		panic(err)
	}
	reply.SetGreeting(greeting)
	reports := laze.ValuesFunc(func(r lazehtml.Report) error {
		fmt.Println(r)
		return nil
	})
	if err := site.Home(ctx, a, reply, os.Stdout, reports); err != nil {
		panic(err)
	}
	// Output: <h1>Hello, &lt;Ada&gt;</h1>
}
