package lazejson_test

import (
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// TestJSONAllocs checks that the calls allocate nothing, for every suite case that succeeds,
// decoded or given as bytes, and marshalled. It is one AllocsPerRun over every case, since
// AllocsPerRun divides by its runs and would hide a fraction.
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
		given laze.Arg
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
			ins[i].given = ins[i].as.At(laze.View{Arena: laze.OpenArena(mem), Offset: *c.Root}).Arg
		}
	}
	a := lazetest.Arena()
	one := func(i int) {
		c := cases[i]
		a.Reset()
		v := ins[i].given
		if c.in != nil {
			x, err := ins[i].from.Decode(c.in, a)
			if err != nil {
				t.Fatalf("%s: %v", c, err)
			}
			v = x.Arg
		}
		if _, err := ins[i].to.Marshal(laze.Value{Type: ins[i].as, Arg: v}); err != nil {
			t.Fatalf("%s: %v", c, err)
		}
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
		t.Fatalf("the cases allocate %v times:\n%s", n, strings.Join(allocating, "\n"))
	}
}
