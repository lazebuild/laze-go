// Hello decodes a user from JSON, checks it, and encodes a reply. It is the program of laze-go's
// README.
package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
)

//go:generate go run laze.build/laze/cmd/laze gen -t ../../templates/go -D importPath=laze.build/laze/examples/hello/gen -o gen schema.json

func main() {
	// Once. Goroutines share the packages and their rules.
	packages, err := lazeprogram.Load(&hello.Compiled)
	if err != nil {
		log.Fatal(err)
	}
	rules := packages.Rules(hello.TypeUser)
	// Writes {"greeting":"Hello, Ada"}.
	if err := greet(rules, os.Stdout, strings.NewReader(`{"name": "Ada"}`)); err != nil {
		log.Fatal(err)
	}
}

func greet(rules *lazeprogram.Rules, response io.Writer, request io.Reader) error {
	// All the memory and all the steps that a request may take. A server keeps an arena for each
	// goroutine, and resets it for each request.
	arena := laze.NewArena(make([]byte, 64<<10), 5<<20)

	// Decode the JSON into the arena, as it is read.
	user, err := lazejson.Unmarshal[hello.User](arena, request)
	if err != nil {
		return err
	}

	// Check the rules of the schema.
	for violation, err := range rules.Check(arena, user) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s: %s", violation.Path(), violation.Message)
	}

	// Build the reply. Allocate what a field points to, then set the field.
	reply, err := hello.NewReply(arena)
	if err != nil {
		return err
	}
	greeting, err := arena.NewString("Hello, " + user.Name().String())
	if err != nil {
		return err
	}
	reply.SetGreeting(greeting)

	// Encode it as JSON, straight to the response.
	return lazejson.Marshal(response, arena, reply)
}
