// Hello decodes a user from JSON, checks it, and encodes a reply. It is the program of laze-go's
// README.
package main

import (
	"fmt"
	"log"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
)

//go:generate go run laze.build/laze/cmd/laze gen -t ../../templates/go -D importPath=laze.build/laze/examples/hello/gen -o gen schema.json

func main() {
	rules, err := lazeprogram.NewRules(hello.TypeUser)
	if err != nil {
		log.Fatal(err)
	}
	reply, err := greet(rules, []byte(`{"name": "Ada"}`))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(reply)) // {"greeting":"Hello, Ada"}
}

func greet(rules *lazeprogram.Rules, request []byte) ([]byte, error) {
	// A server keeps these for each goroutine, and resets arena for each request.
	var arena laze.Arena                            // the request and its reply
	work := laze.Work{Memory: make([]byte, 64<<10)} // all that the check and the codec work in
	var codec lazejson.Codec

	// Decode the JSON into the arena.
	value, err := codec.Unmarshal(hello.TypeUser, request, &arena)
	if err != nil {
		return nil, err
	}
	user := hello.User{VIEW: value.View}

	// Check the rules of the schema.
	for violation, err := range rules.Check(&work, value) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s: %s", violation.Path(), violation.Message)
	}

	// Build the reply. Allocate what a field points to, then set the field.
	reply, err := hello.NewReply(&arena)
	if err != nil {
		return nil, err
	}
	greeting, err := arena.NewString("Hello, " + user.Name().String())
	if err != nil {
		return nil, err
	}
	reply.SetGreeting(greeting)

	return codec.MarshalAppend(nil, &work, reply.VALUE())
}
