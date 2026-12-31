package laze_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"laze.build/laze/internal/lazetest"
)

// TestFuncHashSuite runs laze/conformance/interfaces/hashes.json, which its README.md describes.
func TestFuncHashSuite(t *testing.T) {
	var suite struct {
		Cases []struct {
			Name, Schema    string
			Imports, Hashes map[string]string
		}
	}
	lazetest.ReadSuite(t, "interfaces/hashes.json", &suite)
	for _, c := range suite.Cases {
		l, err := lazetest.Build(c.Schema, func(name string) ([]byte, error) { return []byte(c.Imports[name]), nil })
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		for path, want := range c.Hashes {
			name, member, _ := strings.Cut(path, ".")
			x, _ := l.Interface(name)
			if i, ok := x.Member(member); !ok || hex.EncodeToString(x.Hash(i)) != want {
				t.Errorf("%s: the hash of %s is not %s", c.Name, path, want)
			}
		}
	}
}
