package lazeschema_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeschema"
)

// This is the resolve suite in laze/conformance/resolve, which its README.md describes. A case with
// given compiles one schema, which only the Rust crate offers, and is skipped.

const resolveSuiteDir = "../.laze/conformance/resolve"

type resolveCase struct {
	Name    string
	Package string
	Schema  string
	Imports map[string]string
	Given   map[string]string
	OK      bool
	File    string
	Error   *lazeschema.Error
}

// run builds a case and returns how it disagrees with the suite, or "".
func (c *resolveCase) run() string {
	name := c.Package
	if name == "" {
		name = "example:case"
	}
	root, err := lazetest.Build(c.Schema, func(name string) ([]byte, error) {
		doc, ok := c.Imports[name]
		if !ok {
			return lazetest.NoDocuments(name)
		}
		return []byte(doc), nil
	})
	if e := (*lazejson.Error)(nil); errors.As(err, &e) {
		err = &lazeschema.Error{Package: name, Code: e.Code, Pointer: lazejson.Pointer([]byte(c.Schema), int(e.Offset))}
	}
	var got *lazeschema.Error
	switch {
	case errors.As(err, &got) && c.Error != nil:
		if got.Package != c.Error.Package || got.Code != c.Error.Code || got.Pointer != c.Error.Pointer {
			return fmt.Sprintf("got %v, want %v", got, c.Error)
		}
		return ""
	case err != nil:
		return fmt.Sprintf("fails %v", err)
	case c.Error != nil:
		return fmt.Sprintf("builds, want %v", c.Error)
	}
	want, _ := hex.DecodeString(c.File)
	if got := root.Schema.Arena.Bytes(); !bytes.Equal(got, want) {
		i := 0
		for i < min(len(got), len(want)) && got[i] == want[i] {
			i++
		}
		return fmt.Sprintf("file of %d bytes, want %d, from byte %d", len(got), len(want), i)
	}
	return ""
}

func TestResolveSuite(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(resolveSuiteDir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatal(fmt.Errorf("no suite in %s: %v", resolveSuiteDir, err))
	}
	var errs []string
	n := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var suite struct{ Cases []resolveCase }
		if err := json.Unmarshal(data, &suite); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, c := range suite.Cases {
			if c.Given != nil {
				continue
			}
			n++
			if msg := c.run(); msg != "" {
				errs = append(errs, fmt.Sprintf("%s: %s: %s", filepath.Base(f), c.Name, msg))
			}
		}
	}
	lazetest.Report(t, "resolve", n, errs)
}
