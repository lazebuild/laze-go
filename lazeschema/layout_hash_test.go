package lazeschema_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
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

// TestNodeJSONSuite runs laze/conformance/names/layouts.json, which its README.md describes.
func TestNodeJSONSuite(t *testing.T) {
	var suite struct {
		Cases []struct {
			Name, Schema string
			JSON         []json.RawMessage
		}
	}
	lazetest.ReadSuite(t, "names/layouts.json", &suite)
	for _, c := range suite.Cases {
		var got []string
		for _, n := range (layout.Layout{VIEW: lazetest.Must(lazetest.Build(c.Schema, lazetest.NoDocuments)).Layout}).Types().All() {
			s := "null"
			if x, ok := n.Json().Get(); ok {
				s = lazetest.Must(lazetest.JSON(laze.Value{Type: layout.TypeNodeJson, View: x.VIEW}))
			}
			got = append(got, s)
		}
		if want := lazetest.Must(json.Marshal(c.JSON)); "["+strings.Join(got, ",")+"]" != string(want) {
			t.Errorf("%s: %s, want %s", c.Name, got, want)
		}
	}
}
