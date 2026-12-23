package lazeschema_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
)

// TestLayoutHashSuite runs laze/conformance/names/layout-hash.json, which its README.md
// describes.
func TestLayoutHashSuite(t *testing.T) {
	data, err := os.ReadFile("../.laze/conformance/names/layout-hash.json")
	if err != nil {
		t.Fatal(err)
	}
	var suite struct {
		Cases []struct {
			Name, Schema string
			Imports      map[string]string
			Hashes       map[string]string
		}
	}
	if err := json.Unmarshal(data, &suite); err != nil {
		t.Fatal(err)
	}
	if len(suite.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range suite.Cases {
		t.Run(c.Name, func(t *testing.T) {
			l, err := lazetest.Build(c.Schema, func(name string) ([]byte, error) { return []byte(c.Imports[name]), nil })
			if err != nil {
				t.Fatal(err)
			}
			if n := (meta.Schema{VIEW: l.Schema}).Declarations().Len(); int(n) != len(c.Hashes) {
				t.Errorf("%d declarations, want %d", n, len(c.Hashes))
			}
			for name, want := range c.Hashes {
				// A rule, an interface and a world are no types, and have no hash.
				rule := want == strings.Repeat("0", 64)
				if got, ok := l.LayoutHash(name); ok == rule || hex.EncodeToString(got[:]) != want {
					t.Errorf("%s: %x, %t, want %s", name, got, ok, want)
				}
			}
		})
	}
}
