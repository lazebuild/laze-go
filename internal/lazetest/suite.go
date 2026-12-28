package lazetest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"laze.build/laze"
)

// Model builds the package of the schema document text, with none that it uses.
func Model(t testing.TB, text string) *laze.Linked {
	t.Helper()
	m, err := Build(text, NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// ReadModel builds the package of the suite file name, a schema document, with the packages it uses
// from the files that imports has for them, whose paths start at the document's directory.
func ReadModel(t testing.TB, name string, imports map[string]string) *laze.Linked {
	t.Helper()
	path := filepath.Join(suiteDir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Build(string(data), func(name string) ([]byte, error) {
		f, ok := imports[name]
		if !ok {
			return nil, os.ErrNotExist
		}
		return os.ReadFile(filepath.Join(filepath.Dir(path), f))
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// ManyImports builds a package whose record r has fields f0 to f79, each an option<u32> of another
// package, more than a path through imports holds. Its v is a tagged variant with the payload r.
func ManyImports(t testing.TB) *laze.Linked {
	t.Helper()
	const packages = 80
	var uses, fields strings.Builder
	for i := range packages {
		fmt.Fprintf(&uses, `,"p%d":"example:p%d"`, i, i)
		fmt.Fprintf(&fields, `,"f%d":"p%d.o"`, i, i)
	}
	m, err := Build(`{"$schema":"laze:schema","$package":"example:root","$use":{`+uses.String()[1:]+`},
		"r":{"$type":"record"`+fields.String()+`},
		"v":{"$type":"variant","$json":{"tag":"t","shorthand":true},"a":"r"}}`, func(name string) ([]byte, error) {
		return []byte(`{"$schema":"laze:schema","$package":"` + name + `","o":{"$type":"option","of":"u32"}}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Lookup returns the type that m declares as name.
func Lookup(t testing.TB, m *laze.Linked, name string) laze.Type {
	t.Helper()
	ty, ok := m.Lookup(name)
	if !ok {
		t.Fatalf("no type %q", name)
	}
	return ty
}

// CaseFile is a file of a codec's suite, with its cases as C and the package of their types.
type CaseFile[C any] struct {
	Name  string
	Model *laze.Linked
	Cases []C
}

// ReadCases reads the case files of a codec's suite, json or cbor, in the order of their names.
func ReadCases[C any](t testing.TB, suite string) []CaseFile[C] {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(suiteDir, suite, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	models := map[string]*laze.Linked{}
	var files []CaseFile[C]
	for _, p := range paths {
		name := filepath.Base(p)
		if name == "schema.json" {
			continue
		}
		var doc struct {
			Schema  string
			Imports map[string]string
			Cases   []C
		}
		ReadSuite(t, filepath.Join(suite, name), &doc)
		m, ok := models[doc.Schema]
		if !ok {
			// Files that share a schema use the same packages.
			schema := filepath.Join(suite, doc.Schema)
			imports := map[string]string{}
			for k, f := range doc.Imports {
				rel, err := filepath.Rel(filepath.Dir(schema), filepath.Join(suite, f))
				if err != nil {
					t.Fatal(err)
				}
				imports[k] = rel
			}
			m = ReadModel(t, schema, imports)
			models[doc.Schema] = m
		}
		files = append(files, CaseFile[C]{name, m, doc.Cases})
	}
	if len(files) == 0 {
		t.Fatalf("no cases in %s", suite)
	}
	return files
}

// Workload is a workload of conformance/bench/json: the JSON text of values and their types.
type Workload struct {
	Name       string
	DecodeOnly bool
	Values     []Text
}

// Text is a value as JSON text.
type Text struct {
	Type laze.Type
	JSON []byte
}

// ReadWorkloads reads the workloads of conformance/bench/json, in report order.
func ReadWorkloads(t testing.TB) []Workload {
	t.Helper()
	const dir = "bench/json"
	var index []struct {
		Name, Schema, Type, Input, Values string
		DecodeOnly                        bool
	}
	ReadSuite(t, dir+"/workloads.json", &index)
	models := map[string]*laze.Linked{}
	var ws []Workload
	for _, x := range index {
		w := Workload{Name: x.Name, DecodeOnly: x.DecodeOnly}
		if x.Values != "" {
			w.Values = readValues(t, dir+"/"+x.Values)
			ws = append(ws, w)
			continue
		}
		m, ok := models[x.Schema]
		if !ok {
			m = ReadModel(t, dir+"/"+x.Schema, nil)
			models[x.Schema] = m
		}
		in, err := os.ReadFile(filepath.Join(suiteDir, dir, x.Input))
		if err != nil {
			t.Fatal(err)
		}
		w.Values = []Text{{Lookup(t, m, x.Type), in}}
		ws = append(ws, w)
	}
	return ws
}

// readValues reads a values file: schema documents as strings, and for each value its schema's index,
// a declaration and its JSON text.
func readValues(t testing.TB, name string) []Text {
	var corpus struct {
		Schemas []string
		Values  []struct {
			Schema      int
			Type, Input string
		}
	}
	ReadSuite(t, name, &corpus)
	models := make([]*laze.Linked, len(corpus.Schemas))
	for i, s := range corpus.Schemas {
		models[i] = Model(t, s)
	}
	texts := make([]Text, len(corpus.Values))
	for i, v := range corpus.Values {
		texts[i] = Text{Lookup(t, models[v.Schema], v.Type), []byte(v.Input)}
	}
	return texts
}
