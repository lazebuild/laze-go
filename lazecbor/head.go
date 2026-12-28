package lazecbor

import (
	"encoding/binary"
	"math"

	"laze.build/laze/internal/codec"
)

// The major types, the top 3 bits of a head's first byte.
const (
	majorUint = iota
	majorNegative
	majorBytes
	majorText
	majorArray
	majorMap
	majorTag
	majorSimple
)

// The first bytes of the simple values and floats, and the break that ends an item of indefinite length.
const (
	firstFalse     = 0xf4
	firstTrue      = 0xf5
	firstNull      = 0xf6
	firstUndefined = 0xf7
	firstHalf      = 0xf9
	firstSingle    = 0xfa
	firstDouble    = 0xfb
	firstBreak     = 0xff
)

// indefinite is the low 5 bits of the first byte of an item without a length, which a break ends.
const indefinite = 31

// head is an item's head: its first byte, the number in it, and its position. The number is the bits of
// a float.
type head struct {
	n     uint64
	at    uint32
	first byte
}

func (h head) major() byte   { return h.first >> 5 }
func (h head) endless() bool { return h.first&31 == indefinite }

// count returns the items or members that h gives. An endless one has the most, more than any input
// holds, as does one with a greater count.
func (h head) count() uint32 { return uint32(min(h.n, math.MaxUint32-1)) }

// class returns the class of h's item, by which an untagged variant takes a case.
func (h head) class() codec.Class {
	switch h.major() {
	case majorUint, majorNegative:
		return codec.ClassNumber
	case majorBytes:
		return codec.ClassBytes
	case majorText:
		return codec.ClassString
	case majorArray:
		return codec.ClassArray
	case majorMap:
		return codec.ClassObject
	}
	switch h.first {
	case firstNull, firstUndefined:
		return codec.ClassNull
	case firstFalse, firstTrue:
		return codec.ClassBool
	case firstHalf, firstSingle, firstDouble:
		return codec.ClassNumber
	}
	return codec.ClassNone
}

// parse reads the head that b starts with, and returns its number, its first byte and its size. It
// reports a size of 0 if b ends first, and false if no head starts so.
func parse(b []byte) (n uint64, first byte, size int, ok bool) {
	if len(b) == 0 {
		return 0, 0, 0, true
	}
	first = b[0]
	low, major := first&31, first>>5
	switch {
	case low < 24:
		return uint64(low), first, 1, true
	case low == indefinite:
		return math.MaxUint64, first, 1, major >= majorBytes && major <= majorMap
	case low > 27:
		return 0, first, 0, false
	}
	size = 1 + 1<<(low-24)
	if len(b) < size {
		return 0, first, 0, true
	}
	switch size {
	case 2:
		n = uint64(b[1])
	case 3:
		n = uint64(binary.BigEndian.Uint16(b[1:]))
	case 5:
		n = uint64(binary.BigEndian.Uint32(b[1:]))
	default:
		n = binary.BigEndian.Uint64(b[1:])
	}
	// A simple value under 32 has no second byte.
	return n, first, size, major != majorSimple || size != 2 || n >= 32
}

// head reads the head at pos. A head that is not one, or is cut short, is syntax at its start, as is a
// break, which ended reads where one may be.
func (d *decoder) head() (head, codec.Fault) {
	at := d.Pos
	b := d.In[at-d.Base:]
	if len(b) < 9 {
		return d.lastHead()
	}
	first := b[0]
	switch low := first & 31; {
	case low < 24:
		d.Pos = at + 1
		return head{uint64(low), at, first}, codec.Fault{}
	case low < 28 && first != majorSimple<<5|24:
		// The number is the first 1, 2, 4 or 8 of the 8 bytes after the first.
		size := uint32(1) << (low - 24)
		d.Pos = at + 1 + size
		return head{binary.BigEndian.Uint64(b[1:9]) >> (64 - 8*size), at, first}, codec.Fault{}
	}
	return d.lastHead()
}

// lastHead is head where the window may end in the head, and for the rare first bytes.
func (d *decoder) lastHead() (head, codec.Fault) {
	for {
		n, first, size, ok := parse(d.From(d.Pos))
		if ok && size > 0 {
			h := head{n, d.Pos, first}
			d.Pos += uint32(size)
			return h, codec.Fault{}
		}
		if !ok || !d.Fill(d.Pos) {
			return head{}, codec.Syntax.At(d.Pos)
		}
	}
}

// ended reports whether a break is next, where an item may be, and reads it.
func (d *decoder) ended() (bool, codec.Fault) {
	if len(d.From(d.Pos)) == 0 && !d.Fill(d.Pos) {
		return false, codec.Syntax.At(d.Pos)
	}
	if d.From(d.Pos)[0] != firstBreak {
		return false, codec.Fault{}
	}
	d.Pos++
	return true, codec.Fault{}
}

// next reports whether the array h, which has no frame, has another item, and counts it off.
func (d *decoder) next(h *head) (bool, codec.Fault) {
	if h.endless() {
		end, f := d.ended()
		return !end && f.Ok(), f
	}
	if h.n == 0 {
		return false, codec.Fault{}
	}
	h.n--
	return true, codec.Fault{}
}
