package laze_test

import (
	"context"
	"fmt"
	"math"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// countdown is an implementation whose call with n makes a call with n - 1 in the same Work, and
// writes how many calls it made to out.
type countdown struct{}

func (countdown) Interface() laze.Interface { return laze.Interface{} }

func (countdown) Height() uint32 { return 0 }

func (c countdown) Call(ctx context.Context, work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	n := args[0].Bits
	if n == 0 {
		return nil
	}
	if err := laze.Call(ctx, c, work, member, []laze.Arg{{Bits: n - 1}}, out); err != nil {
		return err
	}
	if args[0].Bits != n {
		return fmt.Errorf("the argument is %d after a call, want %d", args[0].Bits, n)
	}
	out.PutU64(0, out.U64(0)+1)
	return nil
}

func TestCallsNestInOneWork(t *testing.T) {
	var a laze.Arena
	work := laze.Work{Memory: make([]byte, 1<<20)}
	for range 2 {
		out := lazetest.Must(a.New(8, 8))
		if err := laze.Call(context.Background(), countdown{}, &work, 0, []laze.Arg{{Bits: 63}}, out); out.U64(0) != 63 || err != nil {
			t.Fatalf("%d calls, %v", out.U64(0), err)
		}
		// One more has an argument past the 64 that a Work holds.
		if err := laze.Call(context.Background(), countdown{}, &work, 0, []laze.Arg{{Bits: 64}}, out); err != laze.ErrTooLarge {
			t.Fatalf("65 arguments: %v", err)
		}
	}
}

// A scalar in memory and in an Arg are the same value, an integer sign-extended.
func TestBits(t *testing.T) {
	l, err := lazetest.Build(`{"$schema":"laze:schema","$package":"example:bits","r":{"$type":"record",
		"bool":"bool","u8":"u8","s8":"s8","s16":"s16","u32":"u32","s32":"s32","s64":"s64","char":"char"}}`, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := l.Lookup("r")
	field := func(name string) laze.Type {
		f, _ := lazetest.FieldOf(r, name)
		return laze.Type{Linked: r.Linked, Index: f.Type()}
	}
	for name, all := range map[string][]int64{
		"bool": {0, 1}, "u8": {0, 255}, "s8": {-1, math.MinInt8, 5}, "s16": {-1, math.MinInt16}, "u32": {math.MaxUint32},
		"s32": {-1, math.MinInt32}, "s64": {-1, math.MinInt64}, "char": {'é', 0x10ffff},
	} {
		ty := field(name)
		v := lazetest.Must(ty.New(new(laze.Arena)))
		for _, x := range all {
			if err := ty.PutBits(v, uint64(x)); err != nil || ty.Bits(v) != uint64(x) {
				t.Errorf("%s: %d reads as %d, %v", name, x, int64(ty.Bits(v)), err)
			}
		}
	}
	char := field("char")
	v := lazetest.Must(char.New(new(laze.Arena)))
	if err := char.PutBits(v, 0xd800); err == nil || v.U32(0) != 0 {
		t.Errorf("a surrogate as a char: %v, wrote %#x", err, v.U32(0))
	}
}

// An empty list or map is a valid argument, also of an arena that never held a value.
func TestEmptyListArgument(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","l":{"$type":"list","of":"string"},"m":{"$type":"map","key":"string","value":"u32"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"l":"l","m":"m"}}}}`, lazetest.NoDocuments)).Interface("i")
	var a laze.Arena
	arg := laze.Arg{Kind: laze.ArgList, List: lazetest.Must(a.NewList(0, 8, 4))}
	if err := x.CheckArgs(&laze.Work{Memory: make([]byte, 1<<20)}, 0, []laze.Arg{arg, arg}); err != nil {
		t.Error(err)
	}
}
