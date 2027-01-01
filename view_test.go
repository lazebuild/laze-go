package laze

import (
	"cmp"
	"io"
	"strings"
	"testing"

	"laze.build/laze/internal/arena"
)

// must returns v, and panics, failing the test, if err is not nil.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func strs(l List) []string {
	var out []string
	for i := range l.Len() {
		out = append(out, l.Index(i, 8).Str(0).String())
	}
	return out
}

func TestNewList(t *testing.T) {
	a := testArena()
	l := must(a.NewList(0, 8, 8))
	if l.Offset() != 8 || l.Len() != 0 {
		t.Errorf("empty list (%d, %d), want (8, 0)", l.Offset(), l.Len())
	}
	l = must(a.NewList(3, 2, 2))
	if l.Len() != 3 || l.Offset()%2 != 0 {
		t.Errorf("list (%d, %d)", l.Offset(), l.Len())
	}
	mustPanic(t, "index past the end", func() { l.Index(3, 2) })
}

func TestFixedAndBox(t *testing.T) {
	a := testArena()
	f := must(a.New(8, 2))
	for i := range uint32(4) {
		f.Fixed(i, 4, 2).PutU16(0, uint16(i+1))
	}
	if f.Fixed(3, 4, 2).U16(0) != 4 {
		t.Errorf("fixed list last %d", f.Fixed(3, 4, 2).U16(0))
	}
	b, target := must(a.New(4, 4)), must(a.New(8, 4))
	target.PutStr(0, must(a.NewString("boxed")))
	b.PutBox(0, target)
	if got := b.Deref().Str(0).String(); got != "boxed" {
		t.Errorf("box %q", got)
	}
	o := must(a.New(16, 8))
	o.PutU64(8, 7)
	o.InitOption(16)
	if o.U8(0) != 1 || o.U64(8) != 0 {
		t.Errorf("option disc %d payload %d", o.U8(0), o.U64(8))
	}
}

// A handle shares what it points to between fields, and only within its arena.
func TestHandles(t *testing.T) {
	a, b := testArena(), testArena()
	s := must(a.NewString("shared"))
	x, y := must(a.New(16, 4)), must(a.New(8, 4))
	x.PutStr(0, s)
	y.PutStr(0, x.Str(0))
	if y.Str(0) != s || y.Str(0).String() != "shared" {
		t.Errorf("shared string %q", y.Str(0).String())
	}
	x.PutList(8, must(a.NewList(2, 4, 4)))
	z := must(b.New(8, 4))
	mustPanic(t, "a string of another arena", func() { z.PutStr(0, s) })
	mustPanic(t, "a list of another arena", func() { z.PutList(0, x.List(8)) })
	mustPanic(t, "a box of another arena", func() { z.PutBox(0, x) })
	none, _ := NewArena(make([]byte, Reserved), 0).NewString("no room")
	if p, _ := panicValue(func() { z.PutStr(0, none) }).(string); !strings.Contains(p, "allocation that failed") {
		t.Errorf("the string of an allocation that failed: panic %q", p)
	}
}

func TestStrCompare(t *testing.T) {
	a := testArena()
	order := []string{"", "a", "ab", "b", "", "�", "😀"}
	for i, x := range order {
		s := must(a.NewString(x))
		for j, y := range order {
			u := must(a.NewString(y))
			want := cmp.Compare(i, j)
			if got := s.CompareString(y); got != want {
				t.Errorf("%q.CompareString(%q) = %d, want %d", x, y, got, want)
			}
			if got := s.Compare(u); got != want {
				t.Errorf("%q.Compare(%q) = %d, want %d", x, y, got, want)
			}
		}
	}
}

// A list of bytes reads and writes where it is, in a staged element as in a value, and no further.
func TestBytesOfStaged(t *testing.T) {
	a := testArena()
	b := a.Build(4, 1)
	copy(must(b.Append()).Elements(4).Bytes(), "abcd")
	copy(must(b.Append()).Elements(4).Bytes(), "efgh")
	l := must(b.Finish())
	if got := string(l.View().Elements(8).Bytes()); got != "abcdefgh" {
		t.Errorf("staged bytes %q", got)
	}
	mustPanic(t, "bytes past the values", func() { l.View().Elements(9).Bytes() })
}

func TestBytesCapacity(t *testing.T) {
	a := testArena()
	x, y := must(a.NewString("ab")), must(a.NewString("cd"))
	_ = append(x.Bytes(), "!!!!!!!!"...)
	_ = append(a.Bytes(), "!!!!!!!!"...)
	if y.String() != "cd" || x.String() != "ab" {
		t.Errorf("append overwrote the arena: %q %q", x.String(), y.String())
	}
}

func TestNewString(t *testing.T) {
	a := testArena()
	if s := must(a.NewString("")); s.Len() != 0 || s.Offset() != 1 {
		t.Errorf("empty string (%d, %d), want (1, 0)", s.Offset(), s.Len())
	}
	n := a.Len()
	_, err := a.NewString("\xff")
	_, text := a.NewText(1, func(w io.Writer) error { _, err := io.WriteString(w, "\xff"); return err })
	if err != ErrInvalidUTF8 || text != ErrInvalidUTF8 || a.Len() != n {
		t.Errorf("text that is not UTF-8: %v and %v, len %d", err, text, a.Len())
	}
	if _, err := a.NewString(string(make([]byte, arena.MaxListBytes+1))); err != ErrTooLarge {
		t.Errorf("string over MaxListBytes: %v", err)
	}
	small := NewArena(make([]byte, 16), 0)
	if _, err := small.NewString("seventeen bytes!!"); err != ErrTooLarge || small.Len() != Reserved {
		t.Errorf("string past the max: %v, len %d", err, small.Len())
	}
}
