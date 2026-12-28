// Pages renders a reply as a web page, with the template templates/home.tmpl.
package main

import (
	"context"
	_ "embed"
	"log"
	"os"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/examples/pages/gen/pages"
	"laze.build/laze/lazehtml"
	"laze.build/laze/lazeprogram"
)

//go:generate go run laze.build/laze/cmd/laze gen -t ../../templates/go -D importPath=laze.build/laze/examples/pages/gen -use ../hello/schema.json -L example:hello=laze.build/laze/examples/hello/gen/hello -L laze:html=laze.build/laze/lazehtml -o gen templates/package.json
//go:generate go run laze.build/laze/cmd/laze compile --html -t templates -use ../hello/schema.json -o pages.laze

//go:embed pages.laze
var file []byte

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	// Once, for each version of the templates.
	set, err := lazeprogram.LoadSet(file, &pages.Compiled)
	if err != nil {
		return err
	}
	work := laze.Work{Memory: make([]byte, 64<<10)} // all that a render works in
	instance, err := lazeprogram.Instantiate(ctx, &work, set)
	if err != nil {
		return err
	}
	export, _ := instance.Export("pages")
	site, err := pages.NewPages(export)
	if err != nil {
		return err
	}

	// For each request, whose goroutine has a work of its own.
	var arena laze.Arena // the reply
	reply, err := hello.NewReply(&arena)
	if err != nil {
		return err
	}
	greeting, err := arena.NewString("Hello, <Ada>")
	if err != nil {
		return err
	}
	reply.SetGreeting(greeting)
	reports := laze.ValuesFunc(func(v laze.View) error {
		log.Print(lazehtml.Report{VIEW: v})
		return nil
	})
	return site.Home(ctx, &work, reply, pages.PagesHomeOutput{Out: os.Stdout, Reports: reports})
}
