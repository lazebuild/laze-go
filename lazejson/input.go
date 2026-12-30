package lazejson

import (
	"encoding/binary"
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
// in is a part of the text, which starts at the offset base, and pos is the byte in it that is read next. in
// is what the window has. Only a look ahead that goes past the window keeps more: the text from look on, on
// the arena's stack. Once it has ended, in is what it kept, and the window has what comes after that.
type input struct {
	a         *arena.Arena
	src       io.Reader // nil once it has ended
	end       error     // what src ended with, or nil for the end of the text
	err       error     // end, once the decoder has read to there. The decode then fails with it.
	window    []byte
	in        []byte // its capacity is what the window, or a look ahead, has room for
	base, pos uint32
	look      uint32 // where in in a look ahead started, or none
	top       uint32 // the arena's End before a look ahead took room there, or 0
	after     int    // how much the window has of what comes after in, or -1 if in is what the window has
	key       text   // a key that has to outlive what is read after it, or none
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
	d.a, d.src, d.window, d.look, d.after = a, r, free[len(free)-n:], none, -1
	d.in = d.window[:0]
	a.SetEnd(a.End() - uint32(n))
}

// here returns the offset of the byte that is read next.
func (d *input) here() uint32 { return d.base + d.pos }

// fill reads more of the text into in, which keeps what it has from pos on, or from look on. It reports false
// if the text has ended.
func (d *input) fill() bool {
	if d.after >= 0 {
		d.base += uint32(len(d.in))
		d.in, d.pos, d.after = d.window[:d.after], 0, -1
		if len(d.in) > 0 {
			return true
		}
	}
	if n := len(d.key.b); n > 0 && d.key.at == 0 {
		// What is read next may go where the key is. The values have room for it, as read checked.
		free := d.a.Free()[:n]
		copy(free, d.key.b)
		d.key = text{free, d.a.Len()}
		d.a.SetLen(d.a.Len() + uint32(n))
	}
	if keep := min(d.pos, d.look); int(keep) == len(d.in) || keep > 0 && len(d.in) == cap(d.in) {
		d.in = d.in[:copy(d.in, d.in[keep:])]
		d.base, d.pos = d.base+keep, d.pos-keep
		if d.look != none {
			d.look = 0
		}
	}
	if len(d.in) == cap(d.in) {
		d.grow()
	}
	// One read fits in the window, as what comes after a look ahead goes there.
	room := uint64(min(cap(d.in)-len(d.in), len(d.window)))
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

// grow gives a look ahead up to twice the room, on the arena's stack. It leaves half of what is free there, for
// the strings that the look ahead reads and for the reader.
func (d *input) grow() {
	if d.look == none {
		return
	}
	if d.top == 0 {
		d.top = d.a.End()
	}
	n, most := uint32(len(d.in)), d.top-d.a.Len()
	if most <= n {
		return
	}
	n += min(n, (most-n+1)/2)
	to := d.a.Buf()[d.top-n : d.top : d.top]
	d.in = to[:copy(to, d.in)]
	d.a.SetEnd(d.top - n)
}

// endLook ends a look ahead where it is, and gives back the room that it took.
func (d *input) endLook() {
	if d.top != 0 {
		after := copy(d.window, d.in[d.pos:])
		d.base, d.pos, d.in = d.here(), 0, d.window[:after]
		d.a.SetEnd(d.top)
	}
	d.look, d.top = none, 0
}

// goBack ends a look ahead, and goes back to where that started. What it read stays on the arena's stack, if the
// window doesn't have all of it, below a word that holds the End before it. kept reports that, and ok whether
// there was room.
func (d *input) goBack() (kept, ok bool) {
	look, n, top := d.look, d.pos, d.top
	d.look, d.top = none, 0
	if top == 0 {
		d.pos = look
		return false, true
	}
	if top-d.a.Len() < n+4 {
		return false, false
	}
	after := copy(d.window, d.in[n:])
	b := d.a.Buf()[top-n-4 : top : top]
	copy(b[4:], d.in[:n])
	binary.LittleEndian.PutUint32(b, top)
	d.a.SetEnd(top - n - 4)
	d.in, d.pos, d.after = b[4:], 0, after
	return true, true
}

// drop gives back the bytes that t has in the values, if they are the last of them.
func (d *input) drop(t text) {
	if t.at != 0 && d.a.Len() == t.at+uint32(len(t.b)) {
		d.a.SetLen(t.at)
	}
}
