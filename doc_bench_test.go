package laze_test

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/lazejson"
)

const refinedDoc = `{"$schema":"laze:schema","$package":"example:refined",
	"item":{"$type":"record","n":"u32","s":"string"},
	"items":{"$type":"list","of":{"$type":"item","$rules":[{"id":"n","expression":"this.n < 1000u"}]}},
	"top":{"$type":"items","$rules":["maxLength(1000)"]}}`

// BenchmarkDocument validates and copies a decoded schema.json document, rich in option<box<T>>,
// and a list of 1000 values of a refined record.
func BenchmarkDocument(b *testing.B) {
	data, err := os.ReadFile(".laze/spec/schema.json")
	if err != nil {
		b.Fatal(err)
	}
	doc, err := lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: meta.TypeSchema}, bytes.NewReader(data))
	if err != nil {
		b.Fatal(err)
	}
	l := model(b, refinedDoc)
	top, _ := l.Lookup("top")
	var sb strings.Builder
	sb.WriteString("[")
	for i := range 1000 {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"n":1,"s":"x"}`)
	}
	sb.WriteString("]")
	refined, err := lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: top}, strings.NewReader(sb.String()))
	if err != nil {
		b.Fatal(err)
	}
	for _, c := range []struct {
		name string
		v    laze.Value
	}{{"schema", doc}, {"refined", refined}} {
		b.Run("validate/"+c.name, func(b *testing.B) {
			work := lazetest.Arena()
			for b.Loop() {
				if err := laze.Validate(work, c.v); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("copy/"+c.name, func(b *testing.B) {
			a := lazetest.Arena()
			for b.Loop() {
				a.Reset()
				lazetest.Copy(a, c.v)
			}
		})
	}
}
