package lazeprogram

import (
	"laze.build/laze"
	"laze.build/laze/internal/arena"
)

// A run works in what its caller's arena has free. Nothing a run keeps in proportion to its program or its
// values is anywhere else.
//
// Built values are values of the arena like any other: list and map blocks, each at a cell of 16 bytes, the
// bytes of strings, also of the output of a call that is a value, and the results of calls. They never move, so a
// slot and a slice of one stay good.
//
// The rest is on the arena's stack, from its end down: the scratch of regexes, the slot stack, and then the piece,
// which grows and shrinks. The piece moves when the slot stack grows, and to give back the room that it has. An
// operation uses the free bytes as scratch, and the code that the run calls has them too.

// self is the memory that is the run's own arena, where its built values are.
const self = spaceMems - 1

// memory is where everything is in a run's arena, and the memories of the values it reads.
type memory struct {
	a    *arena.Arena
	buf  []byte // the arena's block
	base uint32 // the end of the values that stay after the run

	regex []byte // the regex matcher's scratch, sized for the program's largest regex
	// slots is where slot 0 of the slot stack is, which goes down from there, and height how many it has. They
	// are the locals of each func running, then its operands.
	slots, height int
	// piece is the last part of the arena's stack, and its capacity is the room that it has. It is the output that a
	// render has not passed on, or the frames of the checks and the rule that a check has open, innermost last.
	piece []byte
	// held is how many calls are open whose output is a value. It is at the end of the piece, which keeps its room
	// meanwhile.
	held uint32

	arenas [spaceMems]*laze.Arena // the arena of each memory
	mems   [spaceMems][]byte      // the block of each memory's arena
}

// open readies m to run in a, with scratch bytes for regexes and height slots. It reports false if a has no room
// for them.
func (m *memory) open(a *laze.Arena, scratch, height int) bool {
	in := (*arena.Arena)(a)
	m.a, m.buf, m.base = in, in.Buf(), in.Len()
	m.arenas[self], m.mems[self] = a, m.buf
	end := int(in.End())
	m.piece = m.buf[end:end:end]
	if !m.take(scratch + 16*height) {
		return false
	}
	m.regex, m.slots, m.height = m.buf[end-scratch:end], end-scratch-16, height
	return true
}

// setMem makes memory k that of the values of a.
func (m *memory) setMem(k uint8, a *laze.Arena) { m.arenas[k], m.mems[k] = a, (*arena.Arena)(a).Buf() }

// top returns the end of the built values.
func (m *memory) top() int { return int(m.a.Len()) }

// place gives the piece size bytes, n bytes below where it ended, and moves what it holds there.
func (m *memory) place(size, n int) {
	end := int(m.a.End()) + cap(m.piece) - n
	at := end - size
	m.piece = m.buf[at : at+copy(m.buf[at:], m.piece) : end]
	m.a.SetEnd(uint32(at))
}

// pack gives back the room that the piece has, unless it holds the output of a call.
func (m *memory) pack() {
	if m.held == 0 {
		m.place(len(m.piece), 0)
	}
}

// lend is pack before code is called, unless that would give the code only a little more.
func (m *memory) lend() {
	if 16*(cap(m.piece)-len(m.piece)) > len(m.a.Free()) {
		m.pack()
	}
}

// widen gives the piece room for n bytes, or reports false if they are not free.
func (m *memory) widen(n int) bool {
	if len(m.piece)+n > cap(m.piece)+len(m.a.Free()) {
		return false
	}
	m.place(len(m.piece)+n, 0)
	return true
}

// free reports whether n bytes past the built values are free, once the piece has given back its room.
func (m *memory) free(n int) bool {
	if n > len(m.a.Free()) {
		m.pack()
	}
	return n <= len(m.a.Free())
}

// take pushes n bytes on the arena's stack, above the piece, or reports false if they are not free.
func (m *memory) take(n int) bool {
	if !m.free(n) {
		return false
	}
	m.place(cap(m.piece), n)
	return true
}

// block returns a new block of n cells, each an empty slot, at the first cell above the built
// values.
func (m *memory) block(n int) (int, bool) {
	at := cells(m.top())
	if !m.free(16*(at+n) - m.top()) {
		return 0, false
	}
	clear(m.buf[16*at : 16*(at+n)])
	m.a.SetLen(uint32(16 * (at + n)))
	return at, true
}

// cells returns the cells n bytes take.
func cells(n int) int { return (n + 15) / 16 }

// slot returns the slot in cell i.
func (m *memory) slot(i int) slot { return ld(m.buf, 16*i) }

// setSlot stores s in cell i.
func (m *memory) setSlot(i int, s slot) { st(m.buf, 16*i, s) }

// get returns slot i of the slot stack, and set stores s there.
func (m *memory) get(i int) slot    { return ld(m.buf, m.slots-16*i) }
func (m *memory) set(i int, s slot) { st(m.buf, m.slots-16*i, s) }
