package laze_test

import (
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// TestBindSuite runs laze/conformance/interfaces/bind.json, which its README.md describes.
func TestBindSuite(t *testing.T) {
	type ref struct {
		Schema    int
		Interface string
		Members   []string
	}
	var suite struct {
		Schemas []string
		Cases   []struct {
			Name           string
			Imports, Given []ref
			Bound          [][]uint32
			Error          *laze.BindError
		}
	}
	lazetest.ReadSuite(t, "interfaces/bind.json", &suite)
	find := func(r ref) laze.Interface {
		x, ok := lazetest.Must(lazetest.Build(suite.Schemas[r.Schema], lazetest.NoDocuments)).Interface(r.Interface)
		if !ok {
			t.Fatalf("no interface %s", r.Interface)
		}
		return x
	}
	for _, c := range suite.Cases {
		var imports []laze.Need
		for _, r := range c.Imports {
			need := laze.Need{Interface: find(r)}
			for _, name := range r.Members {
				i, ok := need.Interface.Member(name)
				if !ok {
					t.Fatalf("%s: no member %s", c.Name, name)
				}
				need.Members = append(need.Members, i)
			}
			imports = append(imports, need)
		}
		var given []laze.Implementation
		for _, r := range c.Given {
			given = append(given, impl{x: find(r)})
		}
		bound, err := laze.Bind(imports, given)
		var members [][]uint32
		for _, b := range bound {
			members = append(members, b.Members)
		}
		failed, _ := errors.AsType[*laze.BindError](err)
		if !reflect.DeepEqual(members, c.Bound) || !reflect.DeepEqual(failed, c.Error) {
			t.Errorf("%s: %v, %v, want %v, %v", c.Name, members, err, c.Bound, c.Error)
		}
	}
}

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
