package laze_test

import (
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// body is the code of the members of an interface, and impl is the interface with it.
type body func(a *laze.Arena, member uint32, args []laze.Arg) (uint64, error)

type impl struct {
	x   laze.Interface
	run body
}

func (i impl) Interface() laze.Interface { return i.x }

func (i impl) Height() uint32 { return 0 }

func (i impl) Run(_ context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	return i.run(a, member, args)
}

type reader func(b []byte) (int, error)

func (r reader) Read(b []byte) (int, error) { return r(b) }

// An empty list or map is a valid argument, also the zero one, which has no arena. A func without a result gives 0,
// whatever its code returns.
func TestEmptyListArgument(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","l":{"$type":"list","of":"string"},"m":{"$type":"map","key":"string","value":"u32"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"l":"l","m":"m"}}}}`, lazetest.NoDocuments)).Interface("i")
	a := lazetest.Arena()
	f := impl{x, func(*laze.Arena, uint32, []laze.Arg) (uint64, error) { return 7, nil }}
	for _, arg := range []laze.Arg{{}, lazetest.Must(a.NewList(0, 8, 4)).Arg()} {
		if bits, err := laze.Call(context.Background(), a, f, 0, []laze.Arg{arg, arg}); bits != 0 || err != nil {
			t.Errorf("%d, %v", bits, err)
		}
	}
}

// The call checks the bits that its code returns, whatever Type.Result gave the code before. An argument that a builder
// staged is not one of the values, so Type.Result copies it.
func TestTypeResult(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","r":{"$type":"record","s":"string"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"x":"r"},"result":"r"}}}`, lazetest.NoDocuments)).Interface("i")
	r, _ := x.MemberType(0)
	a, other := lazetest.Arena(), lazetest.Arena()
	name := func(v laze.View, s string) laze.Arg {
		v.PutStr(0, lazetest.Must(v.Arena.NewString(s)))
		return v.Arg()
	}
	b := a.Build(8, 4)
	staged := name(lazetest.Must(b.Append()), "Bob")
	call := func(arg laze.Arg, past uint64) (string, error) {
		bits, err := laze.Call(t.Context(), a, impl{x, func(a *laze.Arena, _ uint32, args []laze.Arg) (uint64, error) {
			bits, err := r.Result(a, args[0])
			return bits + past, err
		}}, 0, []laze.Arg{arg})
		if err != nil {
			return "", err
		}
		return laze.View{Arena: a, Offset: uint32(bits)}.Str(0).String(), nil
	}
	ada := name(lazetest.Must(r.New(other)), "Ada")
	for want, arg := range map[string]laze.Arg{"Ada": ada, "Bob": staged} {
		if got, err := call(arg, 0); err != nil || got != want {
			t.Errorf("%q, %v, want %s", got, err, want)
		}
	}
	if _, err := call(ada, 1000); err == nil || !strings.HasPrefix(err.Error(), "call_failed: the result is not valid: out_of_bounds") {
		t.Errorf("the bits of another place: %v", err)
	}
}

// A func reads a byte or more from a source that sometimes gives none, and one that never gives any refuses.
func TestSourceWithoutBytes(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case",
		"i":{"$type":"interface","f":{"$type":"func","params":{"from":{"$type":"source","of":"u8"}}}}}`, lazetest.NoDocuments)).Interface("i")
	for after, want := range map[int]error{3: nil, math.MaxInt: io.ErrNoProgress} {
		from := reader(func([]byte) (int, error) {
			if after--; after < 0 {
				return 1, nil
			}
			return 0, nil
		})
		n := 0
		_, err := laze.Call(t.Context(), lazetest.Arena(), impl{x, func(_ *laze.Arena, _ uint32, args []laze.Arg) (_ uint64, err error) {
			n, err = args[0].Stream.(io.Reader).Read(make([]byte, 1))
			return 0, err
		}}, 0, []laze.Arg{{Stream: from}})
		if !errors.Is(err, want) || n != 1 && want == nil {
			t.Errorf("%d bytes and %v, want %v", n, err, want)
		}
	}
}
