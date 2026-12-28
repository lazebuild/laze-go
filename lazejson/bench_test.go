package lazejson_test

import (
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// workload is a workload of conformance/bench/json, with a codec for each of its values.
type workload struct {
	name   string
	encode bool
	values []benchValue
}

type benchValue struct {
	c  codec
	in []byte
}

func loadWorkloads(t testing.TB) []workload {
	var ws []workload
	for _, w := range lazetest.ReadWorkloads(t) {
		x := workload{name: w.Name, encode: !w.DecodeOnly}
		for _, v := range w.Values {
			x.values = append(x.values, benchValue{newCodec(v.Type), v.JSON})
		}
		ws = append(ws, x)
	}
	return ws
}

func (w *workload) bytes() int64 {
	var n int64
	for _, v := range w.values {
		n += int64(len(v.in))
	}
	return n
}

// BenchmarkJSON runs each workload of conformance/bench/json. One op is one pass over its values,
// unmarshalling into one arena, or marshalling into one output, reset between values. MB/s is input
// bytes per op in both directions.
func BenchmarkJSON(b *testing.B) {
	for _, w := range loadWorkloads(b) {
		b.Run("decode/"+w.name, func(b *testing.B) {
			a := new(laze.Arena)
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
				if vs[i], err = v.c.Unmarshal(v.in, new(laze.Arena)); err != nil {
					b.Fatal(err)
				}
			}
			out := make([]byte, 0, w.bytes())
			b.SetBytes(w.bytes())
			b.ReportAllocs()
			for b.Loop() {
				for i, v := range w.values {
					var err error
					if out, err = v.c.MarshalAppend(out[:0], vs[i]); err != nil {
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
				x, err := v.c.Unmarshal(in, new(laze.Arena))
				if err != nil {
					t.Fatalf("%s %d: decode: %v", w.name, i, err)
				}
				if _, err := laze.Validate(new(laze.Arena), x); err != nil {
					t.Fatalf("%s %d: %v", w.name, i, err)
				}
				if outs[k], err = v.c.Marshal(x); err != nil {
					t.Fatalf("%s %d: encode: %v", w.name, i, err)
				}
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
