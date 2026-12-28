package lazejson_test

import (
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// BenchmarkJSON runs each workload of conformance/bench/json. One op is one pass over its values,
// unmarshalling into one arena, or marshalling into one output, reset between values. MB/s is input
// bytes per op in both directions.
func BenchmarkJSON(b *testing.B) {
	for _, w := range lazetest.ReadWorkloads(b) {
		cs, size := make([]codec, len(w.Values)), 0
		for i, v := range w.Values {
			cs[i] = newCodec(v.Type)
			size += len(v.JSON)
		}
		b.Run("decode/"+w.Name, func(b *testing.B) {
			a := new(laze.Arena)
			pass := func() {
				for i, v := range w.Values {
					a.Reset()
					if _, err := cs[i].Unmarshal(v.JSON, a); err != nil {
						b.Fatal(err)
					}
				}
			}
			pass()
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				pass()
			}
		})
		if w.DecodeOnly {
			continue
		}
		b.Run("encode/"+w.Name, func(b *testing.B) {
			vs := make([]laze.Value, len(cs))
			for i, c := range cs {
				var err error
				if vs[i], err = c.Unmarshal(w.Values[i].JSON, new(laze.Arena)); err != nil {
					b.Fatal(err)
				}
			}
			out := make([]byte, 0, size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				for i, c := range cs {
					var err error
					if out, err = c.MarshalAppend(out[:0], vs[i]); err != nil {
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
	for _, w := range lazetest.ReadWorkloads(t) {
		canonical := !w.DecodeOnly && w.Name != "schema.json#schema"
		for i, v := range w.Values {
			c, in := newCodec(v.Type), v.JSON
			var outs [2][]byte
			for k := range outs {
				x, err := c.Unmarshal(in, new(laze.Arena))
				if err != nil {
					t.Fatalf("%s %d: decode: %v", w.Name, i, err)
				}
				if _, err := laze.Validate(new(laze.Arena), x); err != nil {
					t.Fatalf("%s %d: %v", w.Name, i, err)
				}
				if outs[k], err = c.Marshal(x); err != nil {
					t.Fatalf("%s %d: encode: %v", w.Name, i, err)
				}
				in = outs[k]
			}
			if canonical && string(outs[0]) != string(v.JSON) {
				t.Errorf("%s %d: encodes as %s", w.Name, i, outs[0])
			}
			if string(outs[0]) != string(outs[1]) {
				t.Fatalf("%s %d: encodes as\n%s\nthen\n%s", w.Name, i, outs[0], outs[1])
			}
			n++
		}
	}
	t.Logf("%d values", n)
}
