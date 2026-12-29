package lazewasm_test

import (
	"context"
	"fmt"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazewasm"
)

// forwarder is a guest whose funcs pass their params to an import, which serve serves.
type forwarder struct {
	guest
	serve func(params []uint64) (uint64, error)
}

func (g *forwarder) Func(_ context.Context, _ laze.Interface, _ uint32, params []uint64) (uint64, error) {
	return g.serve(params)
}

// putter is host code of a func that puts v in its sink.
type putter struct {
	x laze.Interface
	v laze.View
}

func (p putter) Interface() laze.Interface { return p.x }

func (p putter) Height() uint32 { return 0 }

func (p putter) Call(_ context.Context, _ uint32, args []laze.Arg, _ *laze.Call) (uint64, error) {
	return 0, args[0].Values.Put(p.v)
}

// TestForwardedSink checks what the caller's sink gets of a guest that passes it to an import: a value of its
// type, and none of a guest that passes a sink of another type, which breaks the ABI.
func TestForwardedSink(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","names":{"$type":"record","a":"string","b":"string"},"nums":{"$type":"record","a":"u32","b":"u32","c":"u32","d":"u32"},
		"e":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"names"}}}},
		"same":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"names"}}}},
		"other":{"$type":"interface","f":{"$type":"func","params":{"to":{"$type":"sink","of":"nums"}}}}}`)
	e, _ := l.Interface("e")
	ctx := context.Background()
	var a laze.Arena
	names, nums := lazetest.Must(a.New(16, 4)), lazetest.Must(a.New(16, 4))
	names.PutStr(0, lazetest.Must(a.NewString("Ada")))
	names.PutStr(8, lazetest.Must(a.NewString("Bob")))
	nums.PutU32(0, 1<<30)
	nums.PutU32(4, 100)
	for _, c := range []struct {
		name, want string
		v          laze.View
	}{
		{"same", "Ada Bob <nil>", names},
		{"other", " call_failed: an argument is not valid: out_of_bounds at offset 1073741824", nums},
	} {
		x, _ := l.Interface(c.name)
		g := new(forwarder)
		h := lazewasm.NewHost(g)
		g.serve = func(params []uint64) (uint64, error) { return h.Serve(ctx, putter{x, c.v}, 0, params) }
		got := ""
		sink := laze.ValuesFunc(func(v laze.View) error { got = v.Str(0).String() + " " + v.Str(8).String(); return nil })
		_, err := h.Call(ctx, e, 0, []laze.Arg{{Kind: laze.ArgValues, Values: sink}}, &laze.Call{Out: new(laze.Arena)})
		if got = fmt.Sprint(got, " ", err); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
