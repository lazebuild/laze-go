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
	a := laze.NewArena(make([]byte, 4<<10), 5<<18)
	user, err := lazejson.Unmarshal[hello.User](a, strings.NewReader(`{ "name": "Ada" }`))
	if err != nil {
		panic(err)
	}
	fmt.Println(user.Name())

	if err := lazejson.Marshal(os.Stdout, a, user); err != nil {
		panic(err)
	}
	// Output:
	// Ada
	// {"name":"Ada"}
}

// A Decoder takes the text as the program gets it, here in the frames of a connection.
func ExampleDecoder() {
	a := laze.NewArena(make([]byte, 4<<10), 5<<18)
	var d lazejson.Decoder
	d.Reset(a, hello.TypeUser)
	for _, frame := range []string{`{ "na`, `me": "A`, `da" }`} {
		if _, err := d.Write([]byte(frame)); err != nil {
			panic(err)
		}
	}
	v, err := d.Value()
	if err != nil {
		panic(err)
	}
	fmt.Println(hello.User{}.WRAP(v.Arg).Name())
	// Output: Ada
}

// An Encoder gives the text a piece at a time, for the program to send when it can.
func ExampleEncoder() {
	a := laze.NewArena(make([]byte, 4<<10), 5<<18)
	user, err := lazejson.Unmarshal[hello.User](a, strings.NewReader(`{ "name": "Ada" }`))
	if err != nil {
		panic(err)
	}
	var e lazejson.Encoder
	e.Reset(a, user.VALUE())
	for {
		piece, err := e.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			panic(err)
		}
		fmt.Printf("%s\n", piece)
	}
	// Output: {"name":"Ada"}
}

// To keep the text as a value, or to send nothing when a value has no JSON, write it to the arena first.
func ExampleMarshal_text() {
	a := laze.NewArena(make([]byte, 4<<10), 5<<18)
	user, err := hello.NewUser(a)
	if err != nil {
		panic(err)
	}
	text, err := a.NewText(1<<10, func(w io.Writer) error { return lazejson.Marshal(w, a, user) })
	if err != nil {
		panic(err)
	}
	fmt.Println(text.Len(), text)
	// Output: 11 {"name":""}
}

// To say where a text is wrong, keep what the decode reads of it.
func ExamplePointer() {
	request := strings.NewReader("{\n  \"name\": 5\n}")
	a := laze.NewArena(make([]byte, 4<<10), 5<<18)
	var text bytes.Buffer
	_, err := lazejson.Unmarshal[hello.User](a, io.TeeReader(request, &text))
	if e, ok := errors.AsType[*lazejson.Error](err); ok {
		line, col := lazejson.LineCol(text.Bytes(), int(e.Offset))
		fmt.Printf("%d:%d: %s at %s\n", line, col, e.Code, lazejson.Pointer(text.Bytes(), int(e.Offset)))
	}
	// Output: 2:11: wrong_type at /name
}
