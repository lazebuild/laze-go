package laze_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"laze.build/laze"
)

// member is an implementation whose calls run it.
type member func(a *laze.Arena) (uint64, error)

func (m member) Interface() laze.Interface { return laze.Interface{} }

func (m member) Height() uint32 { return 0 }

func (m member) Call(_ context.Context, a *laze.Arena, _ uint32, _ []laze.Arg, _ laze.CallOptions) (uint64, error) {
	return m(a)
}

func TestCallKeepsTheValuesOfItsArena(t *testing.T) {
	errFailed := errors.New("failed")
	add := func(out *laze.Arena) uint64 {
		s, err := out.NewString("added")
		if err != nil {
			t.Fatal(err)
		}
		return uint64(s.Offset())
	}
	for _, before := range []string{"", "kept"} {
		var out laze.Arena
		if before != "" {
			if _, err := out.NewString(before); err != nil {
				t.Fatal(err)
			}
		}
		n := out.Len()
		run := func(m member) (r uint64, err error, panicked any) {
			defer func() { panicked = recover() }()
			r, err = laze.Call(context.Background(), m, &out, 0, nil, laze.CallOptions{})
			return r, err, nil
		}
		check := func(what string, ok bool) {
			t.Helper()
			if got := string(out.Bytes()[min(n, laze.Reserved):]); !ok || out.Len() != n || got != before {
				t.Errorf("%s: %d bytes with %q, want %d with %q", what, out.Len(), got, n, before)
			}
		}
		_, err, _ := run(func(out *laze.Arena) (uint64, error) { return add(out), errFailed })
		check("a call that fails", err == errFailed)
		_, _, p := run(func(out *laze.Arena) (uint64, error) { add(out); out.Reset(); return 0, nil })
		check("a call that resets out", p != nil)
		_, err, p = run(func(out *laze.Arena) (uint64, error) { add(out); out.Truncate(n); return 0, nil })
		check("a call that drops its own values", err == nil && p == nil)
		_, _, p = run(func(out *laze.Arena) (uint64, error) {
			laze.Call(context.Background(), member(func(*laze.Arena) (uint64, error) { return 0, nil }), out, 0, nil, laze.CallOptions{})
			out.Reset()
			return 0, nil
		})
		check("a call that resets out after a call of its own", p != nil)
		if before != "" {
			_, _, p = run(func(out *laze.Arena) (uint64, error) { out.Truncate(laze.Reserved); return 0, nil })
			check("a call that drops the values before it", p != nil)
		}
		if at, err, _ := run(func(out *laze.Arena) (uint64, error) { return add(out), nil }); err != nil || uint32(at) < n || out.Len() <= n {
			t.Errorf("a call that adds a value: %v at %d, %d bytes", err, at, out.Len())
		}
		out.Reset()
	}
}

// A caller may have a builder open during a call that fails with one of its own open.
func TestFailedCallDropsItsBuilder(t *testing.T) {
	var a laze.Arena
	b := a.Build(4, 4)
	defer b.Discard()
	for range 2 {
		v, err := b.Append()
		if err != nil {
			t.Fatal(err)
		}
		v.PutU32(0, 7)
		errFailed := errors.New("failed")
		if _, err := laze.Call(context.Background(), member(func(a *laze.Arena) (uint64, error) {
			b := a.Build(8, 4)
			b.Append()
			return 0, errFailed
		}), &a, 0, nil, laze.CallOptions{}); err != errFailed {
			t.Fatal(err)
		}
	}
	if l, err := b.Finish(); err != nil || l.Len() != 2 || l.Index(1, 4).U32(0) != 7 {
		t.Errorf("a list of %d, %v", l.Len(), err)
	}
}

// countdown is an implementation whose call with n makes a call with n - 1 in the same arena.
type countdown struct{ member }

func (c countdown) Call(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg, o laze.CallOptions) (uint64, error) {
	n := args[0].Bits
	if n == 0 {
		return 0, nil
	}
	r, err := laze.Call(ctx, c, a, member, []laze.Arg{{Bits: n - 1}}, o)
	if args[0].Bits != n {
		return 0, fmt.Errorf("the argument is %d after a call, want %d", args[0].Bits, n)
	}
	return r + 1, err
}

// A copy of an arena without values is an arena of its own, so its calls have arguments of their own.
func TestCallsInACopyOfTheArena(t *testing.T) {
	var a laze.Arena
	laze.Call(context.Background(), countdown{}, &a, 0, []laze.Arg{{Bits: 0}}, laze.CallOptions{})
	b := a
	outer := nested(func() {
		laze.Call(context.Background(), countdown{}, &b, 0, []laze.Arg{{Bits: 0}}, laze.CallOptions{})
	})
	if r, err := laze.Call(context.Background(), outer, &a, 0, []laze.Arg{{Bits: 7}}, laze.CallOptions{}); r != 7 || err != nil {
		t.Errorf("the argument is %d after a call in a copy, want 7, %v", r, err)
	}
}

// nested is an implementation whose call runs it, and then returns its argument.
type nested func()

func (n nested) Interface() laze.Interface { return laze.Interface{} }

func (n nested) Height() uint32 { return 0 }

func (n nested) Call(_ context.Context, _ *laze.Arena, _ uint32, args []laze.Arg, _ laze.CallOptions) (uint64, error) {
	n()
	return args[0].Bits, nil
}

func TestCallsNestInOneArena(t *testing.T) {
	var a laze.Arena
	for range 2 {
		if r, err := laze.Call(context.Background(), countdown{}, &a, 0, []laze.Arg{{Bits: 100}}, laze.CallOptions{}); r != 100 || err != nil {
			t.Fatalf("%d calls, %v", r, err)
		}
	}
}
