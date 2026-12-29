package lazewasm_test

import (
	"context"
	"testing"

	"laze.build/laze"
	"laze.build/laze/lazewasm"
)

// dirty is a guest whose funcs pass their param to the import of their name and return its result, each
// with other bits above the 32 of an i32.
type dirty struct {
	guest
	h     *lazewasm.Host
	param uint64 // of the last call
}

func (g *dirty) Func(ctx context.Context, x laze.Interface, member uint32, params []uint64) (uint64, error) {
	g.calls++
	g.param = params[0]
	r, err := g.h.Serve(ctx, same{x}, member, []uint64{params[0] | 7<<32})
	return r | 7<<32, err
}

// same is host code of funcs that check their argument and return it.
type same struct{ x laze.Interface }

func (s same) Interface() laze.Interface { return s.x }

func (s same) Height() uint32 { return 0 }

func (s same) Call(_ context.Context, member uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
	return args[0].Bits, s.x.CheckArgs(member, args, call.Out)
}

// TestScalars checks that a scalar crosses to a guest and back as the low 32 bits of a core value, to which
// a narrow integer is extended, and that a bool, a char or an enum that is not a value of its type fails
// before the guest, which would trap.
func TestScalars(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","ab":{"$type":"enum","cases":["a","b"]},
		"i":{"$type":"interface","bool":{"$type":"func","params":{"x":"bool"},"result":"bool"},"char":{"$type":"func","params":{"x":"char"},"result":"char"},
		"enum":{"$type":"func","params":{"x":"ab"},"result":"ab"},"s8":{"$type":"func","params":{"x":"s8"},"result":"s8"},
		"u8":{"$type":"func","params":{"x":"u8"},"result":"u8"},"s16":{"$type":"func","params":{"x":"s16"},"result":"s16"},
		"u16":{"$type":"func","params":{"x":"u16"},"result":"u16"}}}`)
	x, _ := l.Interface("i")
	const bits = 0xf6f5f4f3
	for _, c := range []struct {
		member    string
		bits, bad uint64
		core      uint64
	}{
		{"bool", 1, 2, 1},
		{"char", 'a', 0xd800, 'a'},
		{"enum", 1, 2, 1},
		{"s8", bits, 0, 0xfffffff3},
		{"u8", bits, 0, 0xf3},
		{"s16", bits, 0, 0xfffff4f3},
		{"u16", bits, 0, 0xf4f3},
	} {
		member, _ := x.Member(c.member)
		g := new(dirty)
		g.h = lazewasm.NewHost(g)
		call := func(bits uint64) (uint64, error) {
			return g.h.Call(context.Background(), x, member, []laze.Arg{{Bits: bits}}, &laze.Call{Out: new(laze.Arena)})
		}
		if c.bad != 0 {
			if _, err := call(c.bad); err == nil || g.calls != 0 {
				t.Errorf("%s of %#x: %v after %d calls", c.member, c.bad, err, g.calls)
			}
		}
		if r, err := call(c.bits); err != nil || g.param != c.core || r != c.core {
			t.Errorf("%s of %#x: the guest got %#x and gave %#x, %v, want %#x", c.member, c.bits, g.param, r, err, c.core)
		}
	}
}
