package lazejson_test

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"laze.build/laze"
)

// TestJSONAllocs checks that the calls of a Codec allocate nothing once their buffers have
// grown. Every suite case that succeeds, unmarshalled or given as bytes, and marshalled with one
// arena and output, allocates only in the first pass. The second pass is one AllocsPerRun over
// every case, since AllocsPerRun divides by its runs and would hide a fraction.
func TestJSONAllocs(t *testing.T) {
	if race {
		t.Skip("the race detector allocates in some runs")
	}
	if testing.Short() {
		t.Skip("big stages 128 MiB items")
	}
	var cases []*suiteCase
	for _, c := range loadSuite(t) {
		if c.Error == nil && c.Invalid == nil {
			cases = append(cases, c)
		}
	}
	type input struct {
		given laze.View
		from  codec
		to    codec
		as    laze.Type
	}
	ins := make([]input, len(cases))
	for i, c := range cases {
		ins[i].as = typ(c.m, lookup(t, c.m, c.Type))
		ins[i].from = newCodec(ins[i].as.Linked, ins[i].as.Index)
		ins[i].to = ins[i].from
		if c.EncodeAs != "" {
			ins[i].as = typ(c.m, lookup(t, c.m, c.EncodeAs))
			ins[i].to = newCodec(ins[i].as.Linked, ins[i].as.Index)
		}
		if c.in == nil {
			mem := unhex(t, c.Arena)
			a := laze.MakeArena(mem, uint32(len(mem)))
			ins[i].given = laze.View{Arena: &a, Offset: *c.Root}
		}
	}
	a := new(laze.Arena)
	var out []byte
	var text bytes.Reader
	one := func(i int) {
		c := cases[i]
		a.Reset()
		v := ins[i].given
		if c.in != nil {
			text.Reset(c.in)
			if _, err := ins[i].from.UnmarshalRead(&text, a); err != nil {
				t.Fatalf("%s: %v", c, err)
			}
			a.Reset()
			x, err := ins[i].from.Unmarshal(c.in, a)
			if err != nil {
				t.Fatalf("%s: %v", c, err)
			}
			v = x.View
		}
		if err := ins[i].to.MarshalWrite(io.Discard, laze.Value{Type: ins[i].as, View: v}); err != nil {
			t.Fatalf("%s: %v", c, err)
		}
		var err error
		if out, err = ins[i].to.MarshalAppend(out[:0], laze.Value{Type: ins[i].as, View: v}); err != nil {
			t.Fatalf("%s: %v", c, err)
		}
	}
	for i := range cases {
		one(i)
	}
	n := testing.AllocsPerRun(1, func() {
		for i := range cases {
			one(i)
		}
	})
	if n != 0 {
		var allocating []string
		for i, c := range cases {
			if k := testing.AllocsPerRun(1, func() { one(i) }); k > 0 {
				allocating = append(allocating, c.String())
			}
		}
		t.Fatalf("warm cases allocate %v times:\n%s", n, strings.Join(allocating, "\n"))
	}
}
