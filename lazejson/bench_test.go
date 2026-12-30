package lazejson_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"laze.build/laze"

	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
)

const benchDir = "../.laze/conformance/bench/json"

// benchValue is one value of a workload: its type, compiled type and JSON text.
type benchValue struct {
	ty laze.Type
	c  codec
	in []byte
}

func newBenchValue(t testing.TB, m *laze.Linked, name string, in []byte) benchValue {
	ty := lookup(t, m, name)
	return benchValue{typ(m, ty), newCodec(m, ty), in}
}

type workload struct {
	name   string
	values []benchValue
	encode bool
}

// loadWorkloads reads conformance/bench/json/workloads.json, in report order.
func loadWorkloads(t testing.TB) []workload {
	data, err := os.ReadFile(filepath.Join(benchDir, "workloads.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index []struct {
		Name, Schema, Type, Input, Values string
		DecodeOnly                        bool
	}
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	models := map[string]*laze.Linked{}
	var ws []workload
	for _, w := range index {
		wl := workload{name: w.Name, encode: !w.DecodeOnly}
		if w.Values != "" {
			wl.values = loadValues(t, filepath.Join(benchDir, w.Values))
			ws = append(ws, wl)
			continue
		}
		m, ok := models[w.Schema]
		if !ok {
			m = fileModel(t, filepath.Join(benchDir, w.Schema), benchDir, nil)
			models[w.Schema] = m
		}
		in, err := os.ReadFile(filepath.Join(benchDir, w.Input))
		if err != nil {
			t.Fatal(err)
		}
		wl.values = []benchValue{newBenchValue(t, m, w.Type, in)}
		ws = append(ws, wl)
	}
	return ws
}

// loadValues reads a values file: schema documents as strings, and per value its schema's index,
// a declaration and its JSON text.
func loadValues(t testing.TB, path string) []benchValue {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Schemas []string
		Values  []struct {
			Schema      int
			Type, Input string
		}
	}
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatal(err)
	}
	models := make([]*laze.Linked, len(corpus.Schemas))
	for i, s := range corpus.Schemas {
		models[i] = resolveModel(t, []byte(s), lazetest.NoDocuments)
	}
	vs := make([]benchValue, len(corpus.Values))
	for i, v := range corpus.Values {
		vs[i] = newBenchValue(t, models[v.Schema], v.Type, []byte(v.Input))
	}
	return vs
}

func (w *workload) bytes() int64 {
	var n int64
	for _, v := range w.values {
		n += int64(len(v.in))
	}
	return n
}

// BenchmarkJSON runs each workload of conformance/bench/json. One op is one pass over its values,
// unmarshalling into one arena, reset between values, or marshalling to nowhere. MB/s is input
// bytes per op in both directions.
func BenchmarkJSON(b *testing.B) {
	for _, w := range loadWorkloads(b) {
		b.Run("decode/"+w.name, func(b *testing.B) {
			a := lazetest.Arena()
			pass := func() {
				for _, v := range w.values {
					a.Reset()
					if _, err := v.c.Unmarshal(v.in, a); err != nil {
						b.Fatal(err)
					}
				}
			}
			pass()
			b.SetBytes(w.bytes())
			b.ReportAllocs()
			for b.Loop() {
				pass()
			}
		})
		if !w.encode {
			continue
		}
		b.Run("encode/"+w.name, func(b *testing.B) {
			vs := make([]laze.Value, len(w.values))
			for i, v := range w.values {
				var err error
				if vs[i], err = v.c.Unmarshal(v.in, lazetest.Arena()); err != nil {
					b.Fatal(err)
				}
			}
			work := lazetest.Arena()
			b.SetBytes(w.bytes())
			b.ReportAllocs()
			for b.Loop() {
				for i, v := range w.values {
					if err := lazejson.Marshal(io.Discard, work, laze.Value{Type: v.ty, View: vs[i].View}); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// TestJSONRoundTrip checks decode, encode, decode, encode over every workload value. Each decoded
// value is valid, the second encoding equals the first, and the first equals the input where the
// bench README says inputs are canonical.
func TestJSONRoundTrip(t *testing.T) {
	n := 0
	for _, w := range loadWorkloads(t) {
		canonical := w.encode && w.name != "schema.json#schema"
		for i, v := range w.values {
			var outs [2][]byte
			in := v.in
			for k := range outs {
				x, err := v.c.Unmarshal(in, lazetest.Arena())
				if err != nil {
					t.Fatalf("%s %d: decode: %v", w.name, i, err)
				}
				if err := laze.Validate(lazetest.Arena(), x); err != nil {
					t.Fatalf("%s %d: %v", w.name, i, err)
				}
				if outs[k], err = v.c.Marshal(x); err != nil {
					t.Fatalf("%s %d: encode: %v", w.name, i, err)
				}
				outs[k] = bytes.Clone(outs[k])
				in = outs[k]
			}
			if canonical && string(outs[0]) != string(v.in) {
				t.Errorf("%s %d: encodes as %s", w.name, i, outs[0])
			}
			if string(outs[0]) != string(outs[1]) {
				t.Fatalf("%s %d: encodes as\n%s\nthen\n%s", w.name, i, outs[0], outs[1])
			}
			n++
		}
	}
	t.Logf("%d values", n)
}
