package lazehtml_test

import (
	"fmt"

	"laze.build/laze"
	"laze.build/laze/lazehtml"
)

func ExampleSanitizeUrl() {
	var a laze.Arena
	for _, s := range []string{"https://laze.build", "javascript:alert(1)"} {
		url, err := lazehtml.SanitizeUrl(&a, s)
		if err != nil {
			panic(err)
		}
		fmt.Println(url.Str())
	}
	// Output:
	// https://laze.build
	// about:invalid#laze
}
