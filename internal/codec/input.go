package codec

import (
	"io"
	"math"

	"laze.build/laze/internal/arena"
)

// maxBytes is the largest input, since offsets are uint32.
const maxBytes = math.MaxUint32

// windowSize is the size of a new window, and maxEmptyReads how many times in a row a reader may give
// no bytes and no error.
const (
	windowSize    = 1 << 14
	maxEmptyReads = 100
)

// Input is what a decoder reads, held in memory or read through a window.
//
// A position is a byte's offset in the whole input. In is the window, the input from position Base on,
// as far as it has been read. For an input in memory that is all of it.
type Input struct {
	In   []byte
	Base uint32
	Pos  uint32
	// Look is where the object starts that a tagged variant reads again once it finds its tag, and Key
	// where a text starts that the decoder still reads in the window. Each is None if there is none.
	Look, Key uint32
	// src is what is left of an input that is read, until it ends, and work the arena whose free space
	// holds the window. failed is the fault that reading ended with, if it did, whatever came of the
	// input before it, and err is src's error that it is for.
	src    io.Reader
	work   *arena.Arena
	failed Fault
	err    error
}

// Open makes r the source of the input, read through a window in work, and returns the window, empty.
func (d *Input) Open(r io.Reader, work *arena.Arena) []byte {
	work.Borrow()
	work.GrowFree(windowSize)
	d.src, d.work = r, work
	return work.Free()[:0]
}

// Close ends what Open started.
func (d *Input) Close() {
	d.work.Return()
	d.src, d.work, d.err, d.failed = nil, nil, nil, Fault{}
}

// Err returns the source's error, if that ended the input.
func (d *Input) Err() error { return d.err }

// Reading reports whether the source may have more of the input.
func (d *Input) Reading() bool { return d.src != nil }

// Fill reads more of the input into the window, keeping it from the least of keep, Look and Key on.
// It reports false at the end of the input, or if reading fails, which the decode then fails with.
func (d *Input) Fill(keep uint32) bool {
	if d.src == nil {
		return false
	}
	return d.refill(min(keep, d.Look, d.Key))
}

// refill is Fill of an input that has not ended. It moves what the window keeps to its start only when
// the window is full, and grows the window when that fills more than half of it. So each byte moves a
// bounded number of times, however little each read gives.
func (d *Input) refill(keep uint32) bool {
	free, n := d.work.Free(), len(d.In)
	if n == len(free) {
		n = copy(free, d.In[keep-d.Base:])
		d.Base = keep
		if n > len(free)/2 && d.work.GrowFree(uint64(len(free))+1) {
			free = d.work.Free()
		}
	}
	d.In = free[:n]
	room := free[n:max(uint64(n), min(uint64(len(free)), maxBytes-uint64(d.Base)))]
	if len(room) == 0 {
		return d.fail(TooLarge, nil)
	}
	for range maxEmptyReads {
		k, err := d.src.Read(room)
		d.In = free[:n+k]
		switch {
		case err == io.EOF:
			d.src = nil
			return k > 0
		case err != nil:
			return d.fail(Refused, err)
		case k > 0:
			return true
		}
	}
	return d.fail(Refused, io.ErrNoProgress)
}

// fail ends the input where it has been read to, with the fault c, and err if that is src's.
func (d *Input) fail(c Code, err error) bool {
	d.failed, d.err, d.src = Fault{c, d.Base + uint32(len(d.In))}, err, nil
	return false
}

// From returns the input that has been read from position at on.
func (d *Input) From(at uint32) []byte { return d.In[at-d.Base:] }
