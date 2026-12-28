package lazejson_test

import (
	"errors"
	"fmt"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/lazejson"
)

func ExampleCodec() {
	var in laze.Arena // one of each for each goroutine, reused
	work := laze.Work{Memory: make([]byte, 1<<20)}
	var codec lazejson.Codec
	v, err := codec.Unmarshal(hello.TypeUser, []byte(`{ "name": "Ada" }`), &in)
	if err != nil {
		panic(err)
	}
	user := hello.User{VIEW: v.View}
	fmt.Println(user.Name())

	text, err := codec.MarshalAppend(nil, &work, user.VALUE())
	if err != nil {
		panic(err)
	}
	fmt.Println(string(text))
	// Output:
	// Ada
	// {"name":"Ada"}
}

func ExampleLineCol() {
	text := []byte("{\n  \"name\": 5\n}")
	var in laze.Arena
	var codec lazejson.Codec
	_, err := codec.Unmarshal(hello.TypeUser, text, &in)
	if e, ok := errors.AsType[*lazejson.Error](err); ok {
		line, col := lazejson.LineCol(text, int(e.Offset))
		fmt.Printf("%d:%d: %s at %s\n", line, col, e.Code, e.Pointer)
	}
	// Output: 2:11: wrong_type at /name
}
