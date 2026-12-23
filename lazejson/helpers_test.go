package lazejson_test

import (
	"laze.build/laze"
	"os"
	"testing"

	"laze.build/laze/lazejson"
)

func lookup(t testing.TB, m *laze.Linked, name string) uint32 {
	t.Helper()
	ty, ok := m.Lookup(name)
	if !ok {
		t.Fatalf("no type %q", name)
	}
	return ty.Index
}

func schemaJSON(t testing.TB) []byte {
	b, err := os.ReadFile("../.laze/spec/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// codeAt returns err's code and offset, or "" and 0 for nil.
func codeAt(err error) (string, int64) {
	if err == nil {
		return "", 0
	}
	e := err.(*lazejson.Error)
	return e.Code, e.Offset
}

// anyDepth is how deeply a value of anySchema's any nests arrays and objects. Each is two levels of
// the 64 a value may nest, a variant and its list or map.
const anyDepth = 32
