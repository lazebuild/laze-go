package lazecbor_test

import (
	"bytes"
	"testing"
	"testing/iotest"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazecbor"
	"laze.build/laze/lazejson"
)

// message is a value of a workload of conformance/bench/json and its message in one form.
type message struct {
	c   codec
	v   laze.Value
	msg []byte
}

func loadMessages(t testing.TB, w lazetest.Workload, form lazecbor.Form) []message {
	var ms []message
	for _, x := range w.Values {
		v, err := new(lazejson.Codec).Unmarshal(x.Type, x.JSON, new(laze.Arena))
		if err != nil {
			t.Fatal(err)
		}
		c := newCodec(x.Type)
		msg, err := c.MarshalAppend(nil, v, form)
		if err != nil {
			t.Fatal(err)
		}
		ms = append(ms, message{c, v, msg})
	}
	return ms
}

// BenchmarkCBOR runs each workload of conformance/bench/json in both forms. One op is one pass over its
// values, unmarshalling into one arena, or marshalling into one output, reset between values. MB/s is
// message bytes per op in both directions.
func BenchmarkCBOR(b *testing.B) {
	ws := lazetest.ReadWorkloads(b)
	for _, f := range forms {
		for _, w := range ws {
			ms := loadMessages(b, w, f.form)
			size := int64(0)
			for _, m := range ms {
				size += int64(len(m.msg))
			}
			if !w.DecodeOnly {
				b.Run(f.name+"/decode/"+w.Name, func(b *testing.B) {
					a := new(laze.Arena)
					pass := func() {
						for _, m := range ms {
							a.Reset()
							if _, err := m.c.Unmarshal(m.msg, a); err != nil {
								b.Fatal(err)
							}
						}
					}
					pass()
					b.SetBytes(size)
					b.ReportAllocs()
					for b.Loop() {
						pass()
					}
				})
				b.Run(f.name+"/encode/"+w.Name, func(b *testing.B) {
					var out []byte
					pass := func() {
						for _, m := range ms {
							var err error
							if out, err = m.c.MarshalAppend(out[:0], m.v, f.form); err != nil {
								b.Fatal(err)
							}
						}
					}
					pass()
					b.SetBytes(size)
					b.ReportAllocs()
					for b.Loop() {
						pass()
					}
				})
			}
		}
	}
}

// TestCBORWorkloads checks that every workload value, whose lists are longer than what a run or the
// window holds, decodes from memory and from a source to a valid value that encodes to the same message.
func TestCBORWorkloads(t *testing.T) {
	for _, w := range lazetest.ReadWorkloads(t) {
		for _, f := range forms {
			for i, m := range loadMessages(t, w, f.form) {
				a, b := new(laze.Arena), new(laze.Arena)
				v, err := m.c.Unmarshal(m.msg, a)
				if err != nil {
					t.Fatalf("%s %d: %v", w.Name, i, err)
				}
				if _, err := laze.Validate(new(laze.Arena), v); err != nil {
					t.Fatalf("%s %d: %v", w.Name, i, err)
				}
				if out, err := m.c.MarshalAppend(nil, v, f.form); err != nil || !bytes.Equal(out, m.msg) {
					t.Fatalf("%s %d: encodes as another message, %v", w.Name, i, err)
				}
				if _, err := m.c.UnmarshalRead(iotest.HalfReader(bytes.NewReader(m.msg)), b); err != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
					t.Fatalf("%s %d: read as another value, %v", w.Name, i, err)
				}
			}
		}
	}
}
