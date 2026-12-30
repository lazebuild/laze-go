package lazejson

import (
	"io"

	"laze.build/laze/internal/arena"
)

// pieceSize is the most bytes of the text that an encode has at a time.
const pieceSize = 4 << 10

// tokens is more than the bytes that an encoder appends to a piece between two calls of room or split, beside
// what split returns: numbers and punctuation.
const tokens = 64

// output is the text that an encoder writes. It goes to w a piece at a time.
type output struct {
	a    *arena.Arena
	w    io.Writer
	out  []byte // the piece, at the end of the arena, whose capacity is fixed
	sent int64  // how much of the text w has
	err  error  // why the text ended early, which the encode fails with
}

// start starts a text for w, in pieces that take at most a quarter of the free bytes.
func (e *output) start(a *arena.Arena, w io.Writer) {
	free := a.Free()
	n := min(pieceSize, len(free)/4)
	e.a, e.w, e.out = a, w, free[len(free)-n:][:0]
	a.SetEnd(a.End() - uint32(n))
	if n <= tokens {
		e.full()
	}
}

// full ends the text where w has it to, because the arena has no room.
func (e *output) full() { e.err = &Error{codeTooLarge.String(), e.sent} }

// give gives b to w. The writer may add values to the arena, so the encoder has nothing in its free bytes.
func (e *output) give(b []byte) {
	n, err := e.a.Write(e.w, b)
	e.err = err
	e.sent += int64(n)
}

// flush gives w the piece but for its last byte, which comma reads. It leaves room for more even if w fails.
func (e *output) flush() {
	n := len(e.out) - 1
	if e.err == nil {
		e.give(e.out[:n])
	}
	e.out = append(e.out[:0], e.out[n])
}

// room makes room in the piece for tokens.
func (e *output) room() {
	if cap(e.out)-len(e.out) < tokens {
		e.flush()
	}
}

// split writes as much of b as it takes for the rest, which it returns, to fit in the piece before tokens.
func (e *output) split(b []byte) []byte {
	for len(b) > cap(e.out)-len(e.out)-tokens {
		if e.err != nil {
			return nil
		}
		n := copy(e.out[len(e.out):cap(e.out)], b)
		e.out, b = e.out[:len(e.out)+n], b[n:]
		e.flush()
	}
	return b
}
