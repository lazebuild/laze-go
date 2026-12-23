// laze is the laze tool, with laze's flags and output. Each command has one usage line:
//
//	laze gen -t <template dir> [-D name=value]... [-use file]... [-L name=location]... -o <dir> input.json
//	laze check [--html] -t <template dir> [-use file]...
//	laze compile [--html] -t <template dir> [-use file]... -o <out>
//
// Each runs the core, laze's liblazec.wasm translated to Go, so it writes the same bytes as laze's
// tool. laze gen runs a generator once for each package of the build of the input (laze
// crates/laze-cli), and formats each .go file it writes as gofmt does. laze check compiles a set in
// text mode, or with --html in HTML mode, and prints each error, or each warning of a set without
// errors. laze compile does too, and writes the set's .laze file, the one lazeprogram.LoadSet
// takes. -use gives the document of a package that the set or the input uses.
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"laze.build/laze/internal/lazegen"
	"laze.build/laze/lazeschema"
)

func main() {
	usage := lazegen.Usage
	for _, u := range []string{checkUsage, compileUsage} {
		usage += "\n             " + strings.TrimPrefix(u, "usage: ")
	}
	err := errors.New(usage)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "gen":
			err = lazegen.Run(os.Args[2:])
		case "check", "compile":
			err = compile(os.Args[1] == "compile", os.Args[2:])
			if e := (*lazeschema.SetError)(nil); errors.As(err, &e) {
				fmt.Fprintln(os.Stderr, e)
				os.Exit(1)
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "laze: %v\n", err)
		os.Exit(1)
	}
}
