// Package lazeprogram runs the programs of schemas and template sets natively (laze
// spec/program.md). It checks values against their schemas' $rules and renders template sets, in a
// laze.Arena of the caller's. A check or render spends the same steps in Go, Rust and TypeScript.
//
// # Rules
//
// A rule is declared on a type object with "$rules", and holds for every value of that type. The
// value is bound to this:
//
//	"user": {
//	  "$type": "record",
//	  "password": "string",
//	  "confirmPassword": "string",
//	  "$rules": [{
//	    "id": "password.confirmation",
//	    "message": "password and confirmation must match",
//	    "expression": "this.password == this.confirmPassword"
//	  }]
//	}
//
// Expressions are type-checked against the schema when it resolves, which compiles them into the
// schema's program. Load loads a package, Packages.Rules gives the rules of a type of it, and Rules.Check
// runs them, reading a value in place and yielding each violation as the loop advances:
//
//	packages, err := lazeprogram.Load(&shop.Compiled)
//	...
//	rules := packages.Rules(shop.TypeUser)
//	...
//	a := laze.NewArena(make([]byte, 64<<10), 5<<20)
//	for v, err := range rules.Check(a, user) {
//		if err != nil {
//			return err
//		}
//		log.Print(v.Path(), ": ", v.Message)
//	}
//
// # Templates
//
// A set is compiled once, to a .laze file, by lazeschema.CompileSet. Packages.LoadSet loads the file, whose
// types are those of the packages. Instantiate links the set to an implementation of each interface it imports,
// host code or another set's export, and reads the values it uses. An Export of the instance is a
// laze.Implementation, so the code that templates/go writes for its interface renders its funcs:
//
//	set, err := packages.LoadSet(file)
//	...
//	in, err := lazeprogram.Instantiate(ctx, a, set, site)
//	...
//	export, _ := in.Export("pages")
//	pages, err := shop.NewPages(export)
//	...
//	err = pages.Order(ctx, a, order, w)
//
// Without generated code, laze.Call renders a func by its index, with its arguments as a []laze.Arg.
//
// A set compiled in lazeschema.HTML mode writes HTML, with each hole escaped for its context. Its
// funcs take one more sink, a laze.Values of a lazehtml.Report for each value that a filter
// replaced. laze's spec/template.md describes the language.
//
// Host code of an imported interface is a laze.Implementation. For a package's interfaces,
// templates/go writes a Go interface and an ImplementX func that makes one of it.
//
// # Memory and steps
//
// Set up once, when a program starts: load the packages, and take the rules and the sets from them. This reads and
// allocates tables, so that a check and a render don't. Packages, Rules, Set and Instance never change, and goroutines
// share them, each with an arena of its own.
//
// Everything that a check or a render needs is taken from its arena: it fails with laze.ErrTooLarge if the arena has
// no room, and with laze.ErrCostLimit if the arena has too few steps left. A func of host code gets the same arena, so
// it takes from the same memory and the same steps.
//
// A value that a render passes to host code, gets from it, or writes as JSON, takes a step for each 8 bytes of it, each
// time. So in a loop, pass the item and not the whole order.
//
// Reading a value takes no memory, and most checks and renders fit in 1 KiB. More is needed only for what they
// build and hold: a string or a list that an expression makes, a result of host code, and the output of a call
// that is a value, as in {% let card = shop.card(book) %}. For that output, the first such call takes half of what is
// free, which the calls in it share. A page may be longer than the arena, as its output leaves in pieces.
//
// A check or a render allocates nothing but an error. The arena itself allocates a little for the first of them,
// and for the first call at each depth, and keeps it.
//
// A render leaves nothing in the arena, also not what a func that it called added. The bytes and the values that a sink
// gets are valid until it returns. A sink has no use of the arena (laze.Arena).
package lazeprogram
