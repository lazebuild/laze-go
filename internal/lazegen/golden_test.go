package lazegen

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestGolden runs each templates/<set>/testdata/<name>.json, as laze gen would, and compares the
// .go file it gives with testdata/<name>.golden. Each line name=value of testdata/params is a -D
// value of every input of the set. An input uses no package. With LAZE_UPDATE=1 the test writes
// each .golden file instead of comparing it, and removes those with no input.
func TestGolden(t *testing.T) {
	update := os.Getenv("LAZE_UPDATE") == "1"
	sets, err := filepath.Glob("../../templates/*/testdata")
	if err != nil || len(sets) == 0 {
		t.Fatalf("no golden inputs: %v", err)
	}
	for _, data := range sets {
		set, err := ReadTemplateSet(filepath.Dir(data))
		if err != nil {
			t.Fatal(err)
		}
		var params [][2]string
		if b, err := os.ReadFile(filepath.Join(data, "params")); err == nil {
			for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
				n, v, ok := strings.Cut(l, "=")
				if !ok {
					t.Fatalf("%s: %q is not name=value", data, l)
				}
				params = append(params, [2]string{n, v})
			}
		}
		inputs, _ := filepath.Glob(filepath.Join(data, "*.json"))
		goldens, _ := filepath.Glob(filepath.Join(data, "*.golden"))
		for _, g := range goldens {
			if slices.Contains(inputs, strings.TrimSuffix(g, ".golden")+".json") {
				continue
			}
			if !update {
				t.Errorf("%s: no input", g)
			} else if err := os.Remove(g); err != nil {
				t.Fatal(err)
			}
		}
		for _, in := range inputs {
			doc, err := os.ReadFile(in)
			if err != nil {
				t.Fatal(err)
			}
			files, err := set.Generate(&Input{Label: in, Doc: doc, Params: params})
			if err != nil {
				t.Fatalf("%s: %v", in, err)
			}
			i := slices.IndexFunc(files, func(f File) bool { return strings.HasSuffix(f.Path, ".go") })
			if i < 0 {
				t.Fatalf("%s: no .go file", in)
			}
			golden := strings.TrimSuffix(in, ".json") + ".golden"
			if update {
				if err := os.WriteFile(golden, files[i].Data, 0o644); err != nil {
					t.Fatal(err)
				}
			} else if b, _ := os.ReadFile(golden); !bytes.Equal(b, files[i].Data) {
				t.Errorf("%s: differs; LAZE_UPDATE=1 rewrites it", golden)
			}
		}
	}
}
