package arena

import (
	"encoding/binary"
	"reflect"
	"testing"
)

func arenaOf(n int) *Arena {
	a := Make(make([]byte, n), 0)
	return &a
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

func TestCacheLines(t *testing.T) {
	if reflect.TypeFor[uintptr]().Size() != 8 {
		t.Skip("the sizes are for 64 bits")
	}
	for _, x := range []reflect.Type{reflect.TypeFor[Arena](), reflect.TypeFor[Call]()} {
		if x.Size()%cacheLine != 0 {
			t.Errorf("%v is %d bytes", x, x.Size())
		}
	}
}

func TestEnds(t *testing.T) {
	a := arenaOf(64)
	at, _ := a.Push(3, 1)
	copy(a.Mem(at), "abc")
	at, _ = a.Push(2, 1)
	copy(a.Mem(at), "de")
	if at != 59 || string(a.Mem(at)) != "deabc" || a.Len() != Reserved {
		t.Fatalf("stack %q at %d, len %d", a.Mem(at), at, a.Len())
	}
	if at, ok := a.Push(8, 8); !ok || at != 48 {
		t.Errorf("an aligned push at %d", at)
	}
	a.SetEnd(61)
	if string(a.Mem(61)) != "abc" {
		t.Errorf("pop: stack %q", a.Mem(61))
	}
	if at, ok := a.Alloc(48, 8); !ok || at != Reserved || a.Len() != 56 {
		t.Errorf("alloc at %d, len %d", at, a.Len())
	}
	if at, ok := a.Alloc(5, 1); !ok || at != 56 {
		t.Errorf("alloc of all that is free at %d, %v", at, ok)
	}
	if _, ok := a.Alloc(1, 1); ok {
		t.Error("alloc in a full arena")
	}
	if _, ok := a.Push(1, 1); ok {
		t.Error("push on a full arena")
	}
	mustPanic(t, "an alignment of 3", func() { a.Alloc(1, 3) })
}

func TestAllocZeroesStale(t *testing.T) {
	a := arenaOf(24)
	at, _ := a.Push(16, 1)
	for i := range a.Mem(at) {
		a.Mem(at)[i] = 0xff
	}
	a.SetEnd(24)
	a.Alloc(1, 1)
	if at, ok := a.Alloc(8, 8); !ok || at != 16 || binary.LittleEndian.Uint64(a.Mem(at)) != 0 || a.Buf()[9] != 0 {
		t.Errorf("alloc over stale bytes: %x", a.Buf())
	}
}

func TestNoMemory(t *testing.T) {
	for _, a := range []*Arena{{}, arenaOf(0), arenaOf(7), arenaOf(8), Open(make([]byte, 16))} {
		if _, ok := a.Alloc(1, 1); ok {
			t.Errorf("alloc in %d bytes", len(a.Buf()))
		}
		if _, ok := a.Push(1, 1); ok {
			t.Errorf("push on %d bytes", len(a.Buf()))
		}
	}
	if _, ok := arenaOf(MaxListBytes+16).Alloc(MaxListBytes+1, 1); ok {
		t.Error("alloc of 2^28 bytes")
	}
}

func TestMem(t *testing.T) {
	a := arenaOf(64)
	at, _ := a.Alloc(4, 4)
	copy(a.Bytes()[at:], "abcd")
	d, _ := a.Push(4, 1)
	if string(a.Mem(at+2)) != "cd" || len(a.Mem(d+1)) != 3 {
		t.Errorf("values %q", a.Mem(at+2))
	}
	mustPanic(t, "Mem(Len)", func() { _ = a.Mem(a.Len())[0] })
	a.SetEnd(64)
	mustPanic(t, "a popped item", func() { _ = a.Mem(d) })
}

func TestCopyDownGather(t *testing.T) {
	a := arenaOf(64)
	for _, s := range []string{"ab", "cd", "ef"} {
		at, _ := a.Push(2, 1)
		copy(a.Mem(at), s)
	}
	p, ok := a.CopyDown(64, 3, 2, 2)
	if !ok || string(a.Mem(p)) != "abcdef" {
		t.Fatalf("CopyDown: %q", a.Mem(p))
	}
	perm, _ := a.Push(8, 1)
	binary.LittleEndian.PutUint32(a.Mem(perm), 58)
	binary.LittleEndian.PutUint32(a.Mem(perm)[4:], 62)
	if p, ok = a.Gather(perm, 2, 2, 1); !ok || string(a.Mem(p)) != "efab" {
		t.Fatalf("Gather: %q", a.Mem(p))
	}
	for _, f := range []func(uint32, uint32, uint32, uint32) (uint32, bool){a.CopyDown, a.Gather} {
		if p, ok := f(0, 0, 2, 8); !ok || p != 8 {
			t.Errorf("n == 0: %d %v", p, ok)
		}
	}
}

// A text is one string at its end, whatever was added between its parts, also other texts. What was added stays.
func TestText(t *testing.T) {
	a := arenaOf(256)
	write := func(w *Text, s string) {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	join := func(w *Text, want string) uint32 {
		t.Helper()
		at, n, ok := w.Join()
		if got := string(a.Bytes()[at:][:n]); !ok || got != want {
			t.Errorf("text %q, %v, want %q", got, ok, want)
		}
		return at
	}
	a.Alloc(3, 1)
	start := a.Len()
	outer := a.NewText()
	write(&outer, "one ")
	write(&outer, "two ")
	other, _ := a.Alloc(5, 8)
	copy(a.Mem(other), "other")
	inner := a.NewText()
	write(&inner, "inner")
	write(&outer, "three ")
	write(&inner, "most")
	join(&inner, "innermost")
	write(&outer, "four")
	join(&outer, "one two three four")
	if string(a.Mem(other)[:5]) != "other" {
		t.Errorf("a value reads %q", a.Mem(other)[:5])
	}
	a.SetLen(start)
	whole := a.NewText()
	write(&whole, "in place")
	if at := join(&whole, "in place"); at != start || a.Len() != start+8 {
		t.Errorf("a text in one piece at %d, and the values end at %d", at, a.Len())
	}
	none := a.NewText()
	if at := join(&none, ""); at != 1 || a.Len() != start+8 {
		t.Errorf("an empty text at %d, and the values end at %d", at, a.Len())
	}
}

// No part is written of a write to a text that has no room for it, nor of a text that has none for its string.
func TestTextTooLarge(t *testing.T) {
	a := arenaOf(28)
	w := a.NewText()
	if _, err := w.Write(make([]byte, 21)); err != ErrTooLarge || a.Len() != Reserved {
		t.Errorf("a write that has no room: %v, and the values end at %d", err, a.Len())
	}
	w.Write([]byte("abc"))
	a.Alloc(1, 1)
	w.Write([]byte("def"))
	if _, _, ok := w.Join(); ok || a.Len() != 23 {
		t.Errorf("a string that has no room: %v, and the values end at %d", ok, a.Len())
	}
}
