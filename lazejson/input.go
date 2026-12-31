package lazejson

import (
	"io"
	"math"

	"laze.build/laze/internal/arena"
)

const (
	// maxBytes is the most bytes of a text, since offsets are uint32.
	maxBytes = math.MaxUint32
	// windowSize is the most bytes of the text that a decode has at a time: the longest number, of 16 KiB, and the
	// byte after it, which ends it.
	windowSize = 16<<10 + 1
)

// input is the text that a decoder reads. It goes through a window of a fixed size, at the end of the arena.
//
// in is the part of the text that the window has, which starts at the offset base, and pos is the byte in it that
// is read next.
type input struct {
	a         *arena.Arena
	src       io.Reader // nil once it has ended
	end       error     // what src ended with, or nil for the end of the text
	err       error     // end, once the decoder has read to there. The decode then fails with it.
	in        []byte    // its capacity is the window
	base, pos uint32
	key       text // a key that has to outlive what is read after it, or none
}

// text is a string that the decoder looks at before it places it. It is in the input, or at the offset at of
// the arena's values, which is 0 for one in the input.
type text struct {
	b  []byte
	at uint32
}

// start starts to read the text of r, through a window that takes at most a quarter of the free bytes.
func (d *input) start(a *arena.Arena, r io.Reader) {
	free := a.Free()
	n := min(windowSize, len(free)/4)
	d.a, d.src, d.in = a, r, free[len(free)-n:][:0]
	a.SetEnd(a.End() - uint32(n))
}

// here returns the offset of the byte that is read next.
func (d *input) here() uint32 { return d.base + d.pos }

// fill reads more of the text into in, which keeps what it has from pos on. It reports false if the text has
// ended.
func (d *input) fill() bool {
	if n := len(d.key.b); n > 0 && d.key.at == 0 {
		// What is read next may go where the key is. The values have room for it, as read checked.
		free := d.a.Free()[:n]
		copy(free, d.key.b)
		d.key = text{free, d.a.Len()}
		d.a.SetLen(d.a.Len() + uint32(n))
	}
	if int(d.pos) == len(d.in) || d.pos > 0 && len(d.in) == cap(d.in) {
		d.in = d.in[:copy(d.in, d.in[d.pos:])]
		d.base, d.pos = d.base+d.pos, 0
	}
	room := uint64(cap(d.in) - len(d.in))
	if room == 0 {
		return d.stop(&Error{codeTooLarge.String(), int64(d.here())})
	}
	// A byte past the most that a text has shows that it is too long.
	room = min(room, maxBytes+1-uint64(d.base)-uint64(len(d.in)))
	if d.src != nil {
		part := d.in[len(d.in):][:room:room]
		n, err := d.a.Read(d.src, part)
		// This panics if n is more than there was room for.
		d.in = d.in[:len(d.in)+len(part[:n])]
		if err != nil {
			d.src = nil
			if err != io.EOF {
				d.end = err
			}
		}
		if uint64(d.base)+uint64(len(d.in)) > maxBytes {
			n, d.in = n-1, d.in[:len(d.in)-1]
			d.src, d.end = nil, &Error{codeTooLarge.String(), maxBytes}
		}
		if n > 0 {
			return true
		}
	}
	return d.stop(d.end)
}

// stop ends the text where it has been read to, with err, and returns false.
func (d *input) stop(err error) bool {
	d.src, d.end, d.err = nil, err, err
	return false
}

// drop gives back the bytes that t has in the values, if they are the last of them.
func (d *input) drop(t text) {
	if t.at != 0 && d.a.Len() == t.at+uint32(len(t.b)) {
		d.a.SetLen(t.at)
	}
}
