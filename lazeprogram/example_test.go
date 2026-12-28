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
	rules, err := lazeprogram.NewRules(hello.TypeUser) // once, shared by goroutines
	if err != nil {
		panic(err)
	}
	var in laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	user, err := hello.NewUser(&in)
	if err != nil {
		panic(err)
	}
	for violation, err := range rules.Check(&work, user.VALUE()) {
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
	set, err := lazeprogram.LoadSet(file, &pages.Compiled)
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	instance, err := lazeprogram.Instantiate(ctx, &laze.Work{Memory: make([]byte, 1<<20)}, set)
	if err != nil {
		panic(err)
	}
	export, _ := instance.Export("pages")
	site, err := pages.NewPages(export)
	if err != nil {
		panic(err)
	}

	var in laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	reply, err := hello.NewReply(&in)
	if err != nil {
		panic(err)
	}
	greeting, err := in.NewString("Hello, <Ada>")
	if err != nil {
		panic(err)
	}
	reply.SetGreeting(greeting)
	reports := laze.ValuesFunc(func(v laze.View) error {
		fmt.Println(lazehtml.Report{VIEW: v})
		return nil
	})
	if err := site.Home(ctx, &work, reply, pages.PagesHomeOutput{Out: os.Stdout, Reports: reports}); err != nil {
		panic(err)
	}
	// Output: <h1>Hello, &lt;Ada&gt;</h1>
}
