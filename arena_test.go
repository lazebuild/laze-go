package laze

import "testing"

func TestArenaBounds(t *testing.T) {
	a := new(Arena)
	v := must(a.New(4, 4))
	a.in().PushTop(16)
	mustPanic(t, "read past lo", func() { v.U64(0) })
}

func mustPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s didn't panic", what)
		}
	}()
	f()
}
