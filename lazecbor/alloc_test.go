package lazecbor_test

import (
	"bytes"
	"io"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazecbor"
)

// TestCBORAllocs checks that the calls of a Codec allocate nothing once their buffers have grown. Every
// message of the suite that decodes is unmarshalled, from memory and from a reader, and its value is
// marshalled in the forms that it has, with one arena and output. AllocsPerRun warms up with a run.
func TestCBORAllocs(t *testing.T) {
	if lazetest.Race {
		t.Skip("the race detector allocates in some runs")
	}
	type message struct {
		c     codec
		in    []byte
		forms []lazecbor.Form
	}
	var ms []message
	for _, c := range loadSuite(t) {
		var fs []lazecbor.Form
		texts := []string{c.CBOR}
		for _, e := range []struct {
			*encoding
			form lazecbor.Form
		}{{c.Map, lazecbor.Map}, {c.Array, lazecbor.Array}} {
			if e.encoding != nil && e.err == nil {
				fs, texts = append(fs, e.form), append(texts, e.text)
			}
		}
		for _, text := range texts {
			if text != "" && c.Error == nil {
				ms = append(ms, message{newCodec(c.ty), lazetest.Unhex(t, text), fs})
			}
		}
	}
	a := new(laze.Arena)
	var out []byte
	var r bytes.Reader
	for _, m := range ms {
		n := testing.AllocsPerRun(1, func() {
			a.Reset()
			r.Reset(m.in)
			if _, err := m.c.UnmarshalRead(&r, a); err != nil {
				t.Fatalf("%x: %v", m.in, err)
			}
			a.Reset()
			v, err := m.c.Unmarshal(m.in, a)
			if err != nil {
				t.Fatalf("%x: %v", m.in, err)
			}
			for _, form := range m.forms {
				if out, err = m.c.MarshalAppend(out[:0], v, form); err != nil {
					t.Fatalf("%x: %v", m.in, err)
				}
				if err := m.c.MarshalWrite(io.Discard, v, form); err != nil {
					t.Fatalf("%x: %v", m.in, err)
				}
			}
		})
		if n != 0 {
			t.Errorf("%x: %v allocations", m.in, n)
		}
	}
	t.Logf("%d messages", len(ms))
}
