package laze_test

import (
	"context"
	"errors"
	"testing"

	"laze.build/laze"
)

// member is an implementation whose calls run it.
type member func(out *laze.Arena) (uint64, error)

func (m member) Interface() laze.Interface { return laze.Interface{} }

func (m member) Height() uint32 { return 0 }

func (m member) Call(_ context.Context, _ uint32, _ []laze.Arg, call *laze.Call) (uint64, error) {
	return m(call.Out)
}

func TestCallKeepsTheValuesOfOut(t *testing.T) {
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
			call := laze.Call{Out: &out}
			r, err = call.Run(context.Background(), m, 0, nil)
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
			call := laze.Call{Out: out}
			call.Run(context.Background(), member(func(*laze.Arena) (uint64, error) { return 0, nil }), 0, nil)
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
