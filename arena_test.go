package laze

import "testing"

func TestArenaBounds(t *testing.T) {
	a := testArena()
	v := must(a.New(4, 4))
	a.in().Push(16, 1)
	mustPanic(t, "read past lo", func() { v.U64(0) })
	mustPanic(t, "truncate past lo", func() { a.Truncate(a.Len() + 1) })
}

// testArena returns an empty arena of 1 MiB.
func testArena() *Arena { return NewArena(make([]byte, 1<<20), 1<<24) }

func mustPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s didn't panic", what)
		}
	}()
	f()
}
