package lazejson_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"laze.build/laze"
	"laze.build/laze/examples/hello/gen/hello"
	"laze.build/laze/lazejson"
)

func ExampleUnmarshal() {
	a := laze.NewArena(make([]byte, 4<<10), 0)
	v, err := lazejson.Unmarshal(a, hello.TypeUser, strings.NewReader(`{ "name": "Ada" }`))
	if err != nil {
		panic(err)
	}
	user := hello.User{VIEW: v.View}
	fmt.Println(user.Name())

	if err := lazejson.Marshal(os.Stdout, a, user.VALUE()); err != nil {
		panic(err)
	}
	// Output:
	// Ada
	// {"name":"Ada"}
}

// To keep the text as a value, or to send nothing when a value has no JSON, write it to the arena first.
func ExampleMarshal_text() {
	a := laze.NewArena(make([]byte, 4<<10), 0)
	user, err := hello.NewUser(a)
	if err != nil {
		panic(err)
	}
	text, err := a.NewText(func(w io.Writer) error { return lazejson.Marshal(w, a, user.VALUE()) })
	if err != nil {
		panic(err)
	}
	fmt.Println(text.Len(), text)
	// Output: 11 {"name":""}
}

// To say where a text is wrong, keep what the decode reads of it.
func ExamplePointer() {
	request := strings.NewReader("{\n  \"name\": 5\n}")
	a := laze.NewArena(make([]byte, 4<<10), 0)
	var text bytes.Buffer
	_, err := lazejson.Unmarshal(a, hello.TypeUser, io.TeeReader(request, &text))
	if e, ok := errors.AsType[*lazejson.Error](err); ok {
		line, col := lazejson.LineCol(text.Bytes(), int(e.Offset))
		fmt.Printf("%d:%d: %s at %s\n", line, col, e.Code, lazejson.Pointer(text.Bytes(), int(e.Offset)))
	}
	// Output: 2:11: wrong_type at /name
}
