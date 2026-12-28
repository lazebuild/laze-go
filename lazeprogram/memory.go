package lazeprogram

import (
	"math"

	"laze.build/laze"
)

// A run's memory is what the caller's laze.Work has of Memory, as 16-byte cells counted from its start. It
// never grows, and nothing a run keeps in proportion to its program or its values is anywhere else.
//
// Built values fill it from the start: list and map blocks, each at a cell, the bytes of strings, and the
// results of calls that are in memory. They never move, so a slot and a slice of one stay good. The
// regions fill memory from the end, each packed against the next: the slot stack, the output stack, the
// scratch of the program running, and the records of the walks. Each is addressed from its own start, so
// it moves in one copy. Between the built values and the first region is free space, which built values
// grow into, which an operation uses as scratch until the next region grows, and which the code that the
// run calls works in.
//
// When the free space or a region is too small, each region is packed to the bytes it holds, and one that
// must grow takes a quarter of what is left. Past that the run stops with stopArena. So whether a run fits
// depends only on the length of its memory and the run, not on what ran there before.

// These are the regions.
const (
	regStack  = iota // the slot stack: the locals of each func running, then its operands
	regOut           // a render's output stack (spec/template.md Output), in bytes
	regRegex         // the regex matcher's scratch, sized for the program's largest regex
	regCalls         // the define calls a render has open, innermost last
	regChecks        // the checks and the rule a check has open, innermost last
	regFrames        // the frames of an equality walk, an argument's walk or a JSON hole's
	regions
)

// region is cap cells from cell at, of which the first used bytes hold its data. It is never given fewer
// than need.
type region struct{ at, cap, used, need int }

// plan is the cells each region of a run takes, which layOut lays out at once: those it wants if
// they fit, else those it needs.
type plan struct {
	need, want   [regions]int
	needs, wants int
}

// cells returns the cells n bytes take.
func cells(n int) int { return (n + 15) / 16 }

// newPlan returns the plan of regions that need the bytes need gives each, and want those want
// gives.
func newPlan(need, want [regions]int) plan {
	var p plan
	for r := range regions {
		p.need[r] = cells(need[r])
		p.want[r] = max(p.need[r], cells(want[r]))
		p.needs += p.need[r]
		p.wants += p.want[r]
	}
	return p
}

// memory is where everything is in a run's memory, and the memories of the values it reads.
type memory struct {
	work *laze.Work
	buf  []byte // its bytes, whole cells
	regs [regions]region
	// stack is the cells of regStack, kept as the regions move, so a slot of the stack is one
	// index into it.
	stack []byte
	top   int // the end of the built values, a byte offset

	arenas [spaceMems]*laze.Arena // the arena of each memory
	mems   [spaceMems][]byte      // the bytes of each memory's arena
	// kept is the memory that the results of calls are in, which is all the built values. It is 0 if the
	// run makes no calls.
	kept uint8
}

// open makes memory that of work, empty, with the regions as p gives them, each empty. A run lays its
// memory out once. It reports false if the work can't hold what the regions need.
func (m *memory) open(work *laze.Work, p *plan) bool {
	// An offset in memory fits a uint32.
	n := min(uint64(len(work.Memory)), math.MaxUint32) &^ 15
	b := work.Memory[:n:n]
	m.work, m.buf = work, b
	end := len(b) / 16
	caps := &p.want
	if p.wants > end {
		if caps = &p.need; p.needs > end {
			return false
		}
	}
	for r := regions - 1; r >= 0; r-- {
		end -= caps[r]
		m.regs[r] = region{at: end, cap: caps[r], need: p.need[r]}
	}
	m.stack = m.region(regStack)
	return true
}

// floor returns the first byte of the first region: the end of the free space.
func (m *memory) floor() int { return 16 * m.regs[0].at }

// clear empties the built values. Every string and block in memory is no longer valid.
func (m *memory) clear() { m.top = 0 }

// packed returns each region's cells packed to the data it holds, or to those it needs.
func (m *memory) packed() (p [regions]int) {
	for r, g := range m.regs {
		p[r] = max(cells(g.used), g.need)
	}
	return p
}

func (m *memory) caps() (p [regions]int) {
	for r, g := range m.regs {
		p[r] = g.cap
	}
	return p
}

// fit lays the regions out to hold free bytes free above the built values and want cells for each
// region, or need cells if want doesn't fit. It reports false if need doesn't fit either.
func (m *memory) fit(want, need [regions]int, free int) bool {
	left := len(m.buf)/16 - cells(m.top+free)
	for _, caps := range [2][regions]int{want, need} {
		sum := 0
		for _, c := range caps {
			sum += c
		}
		if sum <= left {
			m.place(caps)
			return true
		}
	}
	return false
}

// unused returns the free space.
func (m *memory) unused() []byte { return m.buf[m.top:m.floor()] }

// tighten packs the regions if they have more room to spare than there is free, before a call that works in
// the free space. room gives a region at most a quarter of what is left, so built values take half of it
// before the regions are packed again, however often they grow.
func (m *memory) tighten() {
	spare := 0
	for _, g := range m.regs {
		spare += g.cap - max(cells(g.used), g.need)
	}
	if 16*spare > len(m.unused()) {
		m.place(m.packed())
	}
}

// place moves the regions to take caps cells each, packed against the end of memory, keeping
// their data. The regions that move up move first, from the highest, then those that move down,
// from the lowest, so none writes over data not yet moved.
func (m *memory) place(caps [regions]int) {
	var to [regions]int
	at := len(m.buf) / 16
	for r := regions - 1; r >= 0; r-- {
		at -= caps[r]
		to[r] = at
	}
	if 16*at < m.top {
		panic("lazeprogram: the regions below the built values")
	}
	move := func(r int) {
		g := m.regs[r]
		copy(m.buf[16*to[r]:], m.buf[16*g.at:16*(g.at+cells(g.used))])
	}
	for r := regions - 1; r >= 0; r-- {
		if to[r] > m.regs[r].at {
			move(r)
		}
	}
	for r := range regions {
		if to[r] < m.regs[r].at {
			move(r)
		}
	}
	for r := range regions {
		m.regs[r].at, m.regs[r].cap = to[r], caps[r]
	}
	m.stack = m.region(regStack)
}

// keep makes the first n bytes the built values, which end with the result of a call.
func (m *memory) keep(n uint32) {
	m.top = int(n)
	*m.arenas[m.kept] = laze.MakeArena(m.buf[:n:n], n)
	m.mems[m.kept] = m.buf[:n]
}

// free makes n bytes free above the built values, keeping what the free space holds.
func (m *memory) free(n int) bool {
	return m.top+n <= m.floor() || m.fit(m.caps(), m.packed(), n)
}

// commit adds the n bytes above the built values, which an operation wrote there, to them.
func (m *memory) commit(n int) {
	if m.top+n > m.floor() {
		panic("lazeprogram: bytes written past the free space")
	}
	m.top += n
}

// block returns a new block of n cells, each an empty slot, at the first cell above the built
// values.
func (m *memory) block(n int) (int, bool) {
	at := cells(m.top)
	if !m.free(16*(at+n) - m.top) {
		return 0, false
	}
	clear(m.buf[16*at : 16*(at+n)])
	m.top = 16 * (at + n)
	return at, true
}

// slot returns the slot in cell i.
func (m *memory) slot(i int) slot { return ld(m.buf, 16*i) }

// setSlot stores s in cell i.
func (m *memory) setSlot(i int, s slot) { st(m.buf, 16*i, s) }

// region returns the bytes of region r.
func (m *memory) region(r int) []byte {
	g := m.regs[r]
	return m.buf[16*g.at : 16*(g.at+g.cap)]
}

// setUsed sets the bytes of region r that hold its data, within its cells.
func (m *memory) setUsed(r, n int) {
	if n > 16*m.regs[r].cap {
		panic("lazeprogram: data past its region")
	}
	m.regs[r].used = n
}

// room makes room in region r for n bytes past those it holds, and free bytes free above the
// built values. The regions may move, and other regions may lose the room they had past the bytes
// they hold, so nothing an operation keeps in free space outlives it.
func (m *memory) room(r, n, free int) bool {
	g := m.regs[r]
	if g.used+n <= 16*g.cap && m.top+free <= m.floor() {
		return true
	}
	want, need := m.caps(), m.packed()
	if least := cells(g.used + n); least > g.cap {
		need[r] = least
		left := len(m.buf)/16 - cells(m.top+free)
		for _, c := range need {
			left -= c
		}
		// It doubles, or takes a quarter of what is left, so it grows few times.
		need[r] += min(least, max(left, 0)/4)
		want[r] = need[r]
	}
	return m.fit(want, need, free)
}

// pushRecord makes room for a record of n cells on region r, holds it, and returns its first byte. A
// record's layout is its user's.
func (m *memory) pushRecord(r, n int) (int, bool) {
	if !m.room(r, 16*n, 0) {
		return 0, false
	}
	g := &m.regs[r]
	at := 16*g.at + g.used
	g.used += 16 * n
	return at, true
}

// record returns the first byte of record i of region r, whose records are n cells each.
func (m *memory) record(r, n, i int) int { return 16*m.regs[r].at + 16*n*i }

// records returns how many records of n cells region r holds.
func (m *memory) records(r, n int) int { return m.regs[r].used / (16 * n) }
