package lazecbor_test

import (
	"fmt"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/lazecbor"
)

// The map form, which is the default, has the names of fields, for a reader that may not have the schema.
func ExampleCodec() {
	var in, work laze.Arena // one of each for each goroutine, reused
	var codec lazecbor.Codec
	v, err := codec.Unmarshal(hello.TypeUser, []byte("\xa1\x64name\x63Ada"), &in)
	if err != nil {
		panic(err)
	}
	user := hello.User{VIEW: v.View}
	fmt.Println(user.Name())

	msg, err := codec.MarshalAppend(nil, &work, user.VALUE())
	if err != nil {
		panic(err)
	}
	fmt.Printf("%x\n", msg)
	// Output:
	// Ada
	// a1646e616d6563416461
}

// The array form has the fields in order, for a reader that has the writer's schema.
func ExampleCodec_array() {
	var in, work laze.Arena // one of each for each goroutine, reused
	codec := lazecbor.Codec{Form: lazecbor.Array}
	v, err := codec.Unmarshal(hello.TypeUser, []byte("\x81\x63Ada"), &in)
	if err != nil {
		panic(err)
	}
	user := hello.User{VIEW: v.View}
	fmt.Println(user.Name())

	msg, err := codec.MarshalAppend(nil, &work, user.VALUE())
	if err != nil {
		panic(err)
	}
	fmt.Printf("%x\n", msg)
	// Output:
	// Ada
	// 8163416461
}
