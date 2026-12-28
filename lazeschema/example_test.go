package lazeschema_test

import (
	"fmt"

	"laze.build/laze"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// A program that reads its schema at run time needs no generated code.
func ExampleBuild() {
	doc, err := lazeschema.Parse([]byte(`{
		"$schema": "laze:schema",
		"$package": "example:shop",
		"item": {
			"$type": "record",
			"name": { "$type": "string", "$rules": ["maxLength(8)"] },
			"count": "u32"
		}
	}`))
	if err != nil {
		panic(err)
	}
	shop, err := lazeschema.Build(doc)
	if err != nil {
		panic(err)
	}
	item, _ := shop.Lookup("item")

	var in laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	var codec lazejson.Codec
	v, err := codec.Unmarshal(item, []byte(`{"name": "wheelbarrow", "count": 2}`), &in)
	if err != nil {
		panic(err)
	}
	rules, err := lazeprogram.NewRules(item)
	if err != nil {
		panic(err)
	}
	for violation, err := range rules.Check(&work, v) {
		if err != nil {
			panic(err)
		}
		fmt.Printf("%s: %s\n", violation.Path(), violation.Message)
	}
	// Output: /name: too long
}
