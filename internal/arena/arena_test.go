package arena

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestTop(t *testing.T) {
	var a Arena
	d1, ok := a.PushTop(3)
	if !ok || d1 != 3 || a.TopLen() != 3 {
		t.Fatalf("push 3: d %d ok %v top %d", d1, ok, a.TopLen())
	}
	copy(a.TopAt(d1), "abc")
	d2, _ := a.PushTop(2)
	copy(a.TopAt(d2), "de")
	if d2 != 5 || !bytes.Equal(a.TopAt(d2), []byte("deabc")) {
		t.Fatalf("top %q at %d", a.TopAt(d2), d2)
	}
	a.TruncateTop(d1)
	if a.TopLen() != 3 || string(a.TopAt(d1)) != "abc" {
		t.Fatalf("pop: top %q", a.TopAt(a.TopLen()))
	}
	if a.Len() != Reserved {
		t.Errorf("values %d, want %d", a.Len(), Reserved)
	}
}

func TestGrowMovesTop(t *testing.T) {
	var a Arena
	d, _ := a.PushTop(4)
	copy(a.TopAt(d), "wxyz")
	for i := range 100 {
		at, _ := a.Alloc(4, 4)
		binary.LittleEndian.PutUint32(a.Bytes()[at:], uint32(i))
		if string(a.TopAt(d)) != "wxyz" {
			t.Fatalf("value %d: top %q", i, a.TopAt(d))
		}
	}
	if a.Len() != Reserved+400 {
		t.Errorf("values %d", a.Len())
	}
	for i := range uint32(100) {
		if got := binary.LittleEndian.Uint32(a.Bytes()[Reserved+4*i:]); got != i {
			t.Fatalf("value %d is %d", i, got)
		}
	}
	d2, _ := a.PushTop(1000)
	if d2 != 1004 || string(a.TopAt(d2)[1000:]) != "wxyz" {
		t.Errorf("after top growth: %q", a.TopAt(d2)[1000:])
	}
}

func TestAllocZeroesStale(t *testing.T) {
	var a Arena
	d, _ := a.PushTop(64)
	for i := range a.TopAt(d) {
		a.TopAt(d)[i] = 0xff
	}
	a.TruncateTop(0)
	at, _ := a.Alloc(8, 8)
	if binary.LittleEndian.Uint64(a.Bytes()[at:]) != 0 {
		t.Errorf("alloc over stale top")
	}
	a.Alloc(4, 4)
	a.Truncate(at)
	if a.Len() != at {
		t.Errorf("truncate: len %d, want %d", a.Len(), at)
	}
	mustPanic(t, "truncate past the end", func() { a.Truncate(at + 1) })
	mustPanic(t, "truncate into the header", func() { a.Truncate(Reserved - 1) })
}

func TestTruncateToLen(t *testing.T) {
	var a Arena
	a.Truncate(a.Len())
	n := a.Len()
	a.Alloc(4, 4)
	a.Truncate(n)
	if a.Len() != 0 {
		t.Errorf("an arena truncated to its length before the first value has %d bytes", a.Len())
	}
	b := Make(make([]byte, 16), 32)
	mustPanic(t, "truncate the caller's bytes", func() { b.Truncate(0) })
}

func TestZero(t *testing.T) {
	var a Arena
	if m := Make(nil, math.MaxUint32); m.buf != nil || m.lo|m.hi|m.base != 0 || m.limit() != a.limit() || a.Len() != 0 || len(a.Bytes()) != 0 {
		t.Fatalf("zero arena %+v", a)
	}
	if at, _ := a.Alloc(0, 1); at != Reserved || a.Len() != Reserved {
		t.Errorf("empty first value at %d, len %d", at, a.Len())
	}
	a.Reset()
	if a.Len() != 0 || cap(a.buf) == 0 {
		t.Errorf("reset: len %d cap %d", a.Len(), cap(a.buf))
	}
	a.buf[:cap(a.buf)][0] = 0xff
	if at, _ := a.Alloc(4, 4); at != Reserved || a.Bytes()[0] != 0 {
		t.Errorf("after reset: at %d header %x", at, a.Bytes()[:Reserved])
	}
}

func TestAllocLimit(t *testing.T) {
	var a Arena
	if _, ok := a.Alloc(MaxListBytes+1, 1); ok || a.Len() != 0 {
		t.Errorf("alloc of 2^28 bytes: %v, len %d", ok, a.Len())
	}
}

func TestEmptyB(t *testing.T) {
	b := make([]byte, 0, 64)
	b = append(b, 0xff)[:0]
	a := Make(b, math.MaxUint32)
	if a.Len() != 0 || a.TopLen() != 0 {
		t.Fatalf("len %d top %d before the first value", a.Len(), a.TopLen())
	}
	at, _ := a.Alloc(16, 8)
	if at != Reserved || &a.Buf()[0] != &b[:1][0] || b[:1][0] != 0 {
		t.Errorf("first value at %d, in b %v", at, &a.Buf()[0] == &b[:1][0])
	}
	if len(a.Buf()) != 64 {
		t.Errorf("span %d, want cap(b)", len(a.Buf()))
	}
}

func TestBadMake(t *testing.T) {
	for _, c := range []struct {
		n   int
		max uint32
	}{{1, math.MaxUint32}, {7, math.MaxUint32}, {0, 0}, {0, 7}, {16, 15}} {
		mustPanic(t, "make", func() { Make(make([]byte, c.n), c.max) })
	}
	mustPanic(t, "bad align", func() { new(Arena).Alloc(1, 3) })
}

func TestFull(t *testing.T) {
	b := make([]byte, 16)
	a := Make(b, uint32(len(b)))
	if _, ok := a.Alloc(1, 1); ok {
		t.Error("alloc in a full arena")
	}
	if _, ok := a.PushTop(1); ok {
		t.Error("push on a full arena")
	}
}

func TestRegion(t *testing.T) {
	b := make([]byte, 32)
	r := Make(b[:16:24], 24)
	if at, _ := r.Alloc(8, 8); at != 16 || &r.Bytes()[16] != &b[16] {
		t.Errorf("region alloc at %d", at)
	}
	if _, ok := r.Alloc(1, 1); ok {
		t.Error("alloc in a full region")
	}
	if _, ok := r.PushTop(1); ok {
		t.Error("push on a full region")
	}
	r.Reset()
	if r.Len() != 16 {
		t.Errorf("reset to %d, want 16", r.Len())
	}
	mustPanic(t, "truncate into b", func() { r.Truncate(15) })
}

func TestGrowthCapped(t *testing.T) {
	a := Make(nil, 100)
	d, _ := a.PushTop(10)
	copy(a.TopAt(d), "0123456789")
	for range 20 {
		a.Alloc(4, 4)
	}
	if string(a.TopAt(d)) != "0123456789" || len(a.Buf()) > 100 {
		t.Errorf("top %q, buf %d", a.TopAt(d), len(a.Buf()))
	}
	for a.Len()+a.TopLen()+4 <= 100 {
		a.Alloc(4, 4)
	}
	if _, ok := a.Alloc(4, 4); ok {
		t.Error("alloc past maxSize")
	}
	if len(a.Buf()) != 100 {
		t.Errorf("buf %d, want 100", len(a.Buf()))
	}
}

func TestSeal(t *testing.T) {
	b := make([]byte, 64)
	a, empty := Over(b), Over(b)
	a.Alloc(8, 8)
	for _, x := range []*Arena{&a, &empty} {
		n := x.Len()
		x.Seal()
		if _, ok := x.Alloc(0, 1); ok && n == 0 {
			t.Error("a first value in a sealed arena")
		}
		if _, ok := x.Alloc(1, 1); ok || x.Len() != n || len(x.Bytes()) != int(n) {
			t.Errorf("a sealed arena of %d bytes has %d", n, x.Len())
		}
	}
}

func TestRewind(t *testing.T) {
	var a Arena
	a.Alloc(8, 8)
	a.Rewind(0)
	if a.Len() != 0 || len(a.Bytes()) != 0 {
		t.Errorf("rewind to 0: len %d", a.Len())
	}
	b := Make(make([]byte, 16, 64), math.MaxUint32)
	b.Alloc(8, 8)
	b.Rewind(16)
	if b.Len() != 16 {
		t.Errorf("rewind: len %d", b.Len())
	}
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

func panics(f func()) (p bool) {
	defer func() { p = recover() != nil }()
	f()
	return false
}

func TestMem(t *testing.T) {
	var a Arena
	if !panics(func() { _ = a.Mem(0)[0] }) {
		t.Error("unopened arena: Mem(0) read")
	}
	at, _ := a.Alloc(4, 4)
	copy(a.Bytes()[at:], "abcd")
	d, _ := a.PushTop(4)
	copy(a.TopAt(d), "wxyz")
	if string(a.Mem(at)) != "abcd" || string(a.Mem(at+2)) != "cd" {
		t.Errorf("values: %q", a.Mem(at))
	}
	if !panics(func() { _ = a.Mem(a.Len())[0] }) {
		t.Error("Mem(Len) read")
	}
	if string(a.Mem(-d)) != "wxyz" || string(a.Mem(-d+3)) != "z" {
		t.Errorf("top: %q", a.Mem(-d))
	}
	if !panics(func() { _ = a.Mem(-(d + 1)) }) {
		t.Error("distance past TopLen")
	}
	for range 10 {
		a.Alloc(1000, 1)
		if string(a.Mem(-d)) != "wxyz" {
			t.Fatalf("after growth: %q", a.Mem(-d))
		}
	}
	a.TruncateTop(0)
	if !panics(func() { _ = a.Mem(-d) }) {
		t.Error("popped item")
	}
}

func TestCopyDownGather(t *testing.T) {
	var a Arena
	for _, s := range []string{"ab", "cd", "ef"} {
		d, _ := a.PushTop(2)
		copy(a.TopAt(d), s)
	}
	p, ok := a.CopyDown(0, 3, 2, 2)
	if !ok || string(a.Bytes()[p:p+6]) != "abcdef" {
		t.Fatalf("CopyDown: %q", a.Bytes()[p:])
	}
	perm, _ := a.PushTop(8)
	binary.LittleEndian.PutUint32(a.TopAt(perm), 6)
	binary.LittleEndian.PutUint32(a.TopAt(perm)[4:], 2)
	if p, ok = a.Gather(perm, 2, 2, 1); !ok || string(a.Bytes()[p:p+4]) != "efab" {
		t.Fatalf("Gather: %q", a.Bytes()[p:])
	}
	for _, f := range []func(uint32, uint32, uint32, uint32) (uint32, bool){a.CopyDown, a.Gather} {
		if p, ok := f(0, 0, 2, 8); !ok || p != 8 {
			t.Errorf("n == 0: %d %v", p, ok)
		}
	}
	full := Make(make([]byte, 8, 16), 16)
	d, _ := full.PushTop(6)
	if _, ok := full.CopyDown(d-6, 1, 6, 1); ok || full.Len() != 8 {
		t.Error("CopyDown past max")
	}
}
