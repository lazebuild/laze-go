// Package lazeprogram runs the programs of schemas and template sets natively (laze
// spec/program.md). It checks values against their schemas' $rules and renders template sets, in a
// laze.Work of the caller's. A check or render spends the same steps and bytes in Go, Rust and
// TypeScript.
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
// schema's program. NewRules loads the rules of a type, and Rules.Check runs them, reading a value
// in place and yielding each violation as the loop advances:
//
//	rules, err := lazeprogram.NewRules(userType)
//	...
//	work := laze.Work{Memory: make([]byte, 64<<10)}
//	for v, err := range rules.Check(&work, user) {
//		if err != nil {
//			return err
//		}
//		log.Print(v.Path(), ": ", v.Message)
//	}
//
// # Templates
//
// A set is compiled once, to a .laze file, by lazeschema.CompileSet. LoadSet loads the file with the
// packages it names. Instantiate links the set to an implementation of each interface it imports,
// host code or another set's export, and reads the values it uses. An Export of the instance is a
// laze.Implementation, so the code that templates/go writes for its interface renders its funcs:
//
//	set, err := lazeprogram.LoadSet(file, &shop.Compiled)
//	...
//	in, err := lazeprogram.Instantiate(ctx, &work, set, site)
//	...
//	export, _ := in.Export("pages")
//	pages, err := shop.NewPages(export)
//	...
//	err = pages.Order(ctx, &work, order, w)
//
// Without generated code, laze.Call renders a func of an Export by its index, with its arguments as
// laze.Args.
//
// A set compiled in lazeschema.HTML mode writes HTML, with each hole escaped for its context. Its
// funcs take one more sink, a laze.ArgValues of a lazehtml.Report for each value that a filter
// replaced. laze's spec/template.md describes the language.
//
// Host code of an imported interface is a laze.Implementation. For a package's interfaces,
// templates/go writes a Go interface and an ImplementX func that makes one of it.
//
// # Limits
//
// A check or render has limits on its steps and on the bytes it builds: those of laze.Work.Limits, or
// laze.UntrustedLimits of the size of its values. What host code spends in the Work it is given counts
// too. Past a limit a check fails with a *CheckError, and a render with a *laze.CallError. In each,
// errors.As finds the laze.Limit.
//
// # Memory
//
// NewRules, LoadSet and Instantiate allocate their tables once, and Rules, Set and Instance are
// safe for concurrent use, each goroutine with a laze.Work of its own. A check or render allocates nothing
// but an error: all it needs is taken from laze.Work.Memory, and it fails with laze.ErrTooLarge if that is
// too little. The bytes and the values that a sink gets are valid until it returns.
//
// A panic in an implementation, a sink or a loop body propagates unchanged and leaves the Work ready
// for the next run.
package lazeprogram
