package arena

import "encoding/binary"

// Text is a string that an arena gathers, and the writer of it. What else is added to the values between two
// writes leaves it in pieces. Each piece but the first comes after pieceHead bytes, which hold where the one
// before it starts and ends.
type Text struct {
	a *Arena
	// At and End are where the last piece starts and ends, and N is the length of all of them.
	At, End, N uint32
}

const pieceHead = 8

// NewText returns an empty text of a.
func (a *Arena) NewText() Text { return Text{a: a} }

// Tail returns the free bytes that the text goes on in, for Add to add the first n of. It returns nil if there is no
// room for a new piece.
func (t *Text) Tail() []byte {
	a := t.a
	if t.N == 0 {
		t.At, t.End = a.lo, a.lo
	} else if t.End != a.lo {
		at, ok := a.Alloc(pieceHead, 1)
		if !ok {
			return nil
		}
		binary.LittleEndian.PutUint32(a.buf[at:], t.At)
		binary.LittleEndian.PutUint32(a.buf[at+4:], t.End)
		t.At, t.End = a.lo, a.lo
	}
	free := a.Free()
	return free[:min(len(free), int(MaxListBytes-t.N))]
}

// Add adds the first n bytes of what Tail returned to the text.
func (t *Text) Add(n int) {
	t.a.lo += uint32(n)
	t.End, t.N = t.a.lo, t.N+uint32(n)
}

// Write adds b, which is not empty, to the text.
func (t *Text) Write(b []byte) (int, error) {
	tail := t.Tail()
	if len(b) > len(tail) {
		return 0, ErrTooLarge
	}
	t.Add(copy(tail, b))
	return len(b), nil
}

// Join returns where the text is as one string, which more than one piece is copied to the end of the values for. It
// reports false if there is no room for that.
func (t *Text) Join() (at, n uint32, ok bool) {
	size := t.End - t.At
	switch {
	case t.N == 0:
		return 1, 0, true
	case size == t.N:
		return t.At, size, true
	}
	a := t.a
	at, ok = a.Reserve(t.N, 1)
	if !ok {
		return 0, 0, false
	}
	a.lo = at + t.N
	// The last piece goes first.
	for left := t.N; ; {
		left -= size
		copy(a.buf[at+left:], a.buf[t.At:t.End])
		if left == 0 {
			return at, t.N, true
		}
		head := a.buf[t.At-pieceHead:]
		t.At, t.End = binary.LittleEndian.Uint32(head), binary.LittleEndian.Uint32(head[4:])
		size = t.End - t.At
	}
}
