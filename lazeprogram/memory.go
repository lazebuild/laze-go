package lazeprogram

import (
	"math"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
)

// A run's memory is the free space of the caller's work arena, as 16-byte cells counted from the
// start of the arena, so a cell's index and a string's offset stay the same as the free space
// grows.
//
// Built values fill it from the start: list and map blocks, each at a cell, and the bytes of
// strings. They never move. The regions fill it from the end, each packed against the next: the
// slot stack, the output stack, the scratch of the program running, and the records of the walks.
// Each is addressed from its own start, so it moves in one copy. Between the built values and the
// first region is free space, which built values grow into, and which an operation uses as scratch
// until the next region grows.
//
// Memory grows only when the free space or a region must, and the arena grows its free space to at
// least twice its size and at most its max. When even that is too small, each region is packed to
// the bytes it holds, and one that must grow takes half of what is left. Past that the run stops
// with stopArena. So whether a run fits depends only on
// the arena's max and the run, not on what ran in the arena before. The run writes only the free
// space, so the arena's values and top are as they were when it ends.
//
// A render shares the arena's max with the arenas of its calls. While they hold bytes, memory may
// take only the rest (share).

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
// the work arena's max allows, else those it needs.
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

// memory is where everything is in a run's memory.
type memory struct {
	work *arena.Arena
	buf  []byte // the work arena's bytes
	regs [regions]region
	// stack is the cells of regStack, kept as the regions move, so a slot of the stack is one
	// index into it.
	stack []byte
	top   int // the end of the built values, a byte offset
	base  int // the first whole cell of the free space, where the built values start
	end   int // the cell after the free space's last
	most  int // the most end may grow to
	// budget is the bytes the arena's max gives memory and the arenas of its calls together.
	budget int
	// laid is the plan of the last check, whose layout the next check of its rules takes as it is
	// if the work arena is as it was, or nil after a render.
	laid *plan
}

// budgetOf returns the budget of a run in work, which an int may not hold on a 32-bit platform.
func budgetOf(work *arena.Arena) int {
	return int(min(uint64(work.Len())+work.FreeMax(), math.MaxInt))
}

// open makes memory the free space of work, empty, opening the arena if it is not yet. That space may end
// before the first whole cell, until layOut grows it.
func (m *memory) open(work *arena.Arena) {
	if work.Len() == 0 {
		work.GrowFree(0)
	}
	lo := int(work.Len())
	m.work, m.buf, m.laid = work, work.Buf(), nil
	m.base = cells(lo)
	m.end = (lo + len(work.Free())) / 16
	m.budget = budgetOf(work)
	m.most = m.budget / 16
	m.top = 16 * m.base
	m.regs = [regions]region{}
	for r := range m.regs {
		m.regs[r].at = m.end
	}
	m.stack = nil
}

// floor returns the first byte of the first region: the end of the free space.
func (m *memory) floor() int { return 16 * m.regs[0].at }

// clear empties the built values. Every string and block in memory is no longer valid.
func (m *memory) clear() { m.top = 16 * m.base }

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
// region, or need cells if want doesn't fit the arena's max. It reports false if need doesn't fit
// either.
func (m *memory) fit(want, need [regions]int, free int) bool {
	below := cells(m.top + free)
	caps, sum := want, 0
	for _, c := range want {
		sum += c
	}
	if below+sum > m.most {
		caps, sum = need, 0
		for _, c := range need {
			sum += c
		}
		if below+sum > m.most {
			return false
		}
	}
	if !m.reach(below + sum) {
		return false
	}
	m.place(caps)
	return true
}

// reach grows the work arena's free space so memory ends at cell end or later, keeping what it
// holds, or reports false if the arena's max can't hold it.
func (m *memory) reach(end int) bool {
	if end <= m.end {
		return true
	}
	lo := int(m.work.Len())
	if !m.work.GrowFree(uint64(16*end - lo)) {
		return false
	}
	m.buf = m.work.Buf()
	m.end = min((lo+len(m.work.Free()))/16, m.most)
	m.stack = m.region(regStack)
	return true
}

// held returns the cells that hold data, or that a region needs.
func (m *memory) held() int {
	n := cells(m.top)
	for r := range m.regs {
		n += max(cells(m.regs[r].used), m.regs[r].need)
	}
	return n
}

// rest returns the bytes of the arena's max that neither memory nor the n bytes of the arenas of a
// call hold, which those arenas share.
func (m *memory) rest(n uint32) uint64 { return uint64(max(m.budget-16*m.held()-int(n), 0)) }

// share leaves n bytes of the arena's max to the arenas of its calls, which hold them. It reports
// false with stopArena if memory holds more than the rest.
func (m *memory) share(n int) bool {
	most := max(m.budget-n, 0) / 16
	if m.end > most {
		held := m.held()
		if held > most {
			return false
		}
		// Half of what is free, so calls that each leave a little less move memory few times.
		m.end = held + (most-held)/2
		m.place(m.packed())
	}
	m.most = most
	return true
}

// trim gives back the buffers of memory and calls past what they hold, if those are more than
// twice that and a sixteenth of the arena's max. A render calls it before each of its calls, so the
// buffers of the renders that wait for one stay within a few times the max at any height.
func (m *memory) trim(calls []laze.Arena) {
	size, used := cap(m.buf), 0
	for i := range calls {
		a := (*arena.Arena)(&calls[i])
		size, used = size+cap(a.Buf()), used+int(a.Len())
	}
	spare := size - m.budget/16
	if spare <= 0 {
		return
	}
	held := m.held()
	if spare <= 2*(16*held+used) {
		return
	}
	m.end = held
	m.place(m.packed())
	m.work.Shrink(uint32(16 * m.end))
	m.buf = m.work.Buf()
	m.stack = m.region(regStack)
	for i := range calls {
		a := (*arena.Arena)(&calls[i])
		a.Shrink(a.Len())
	}
}

// place moves the regions to take caps cells each, packed against the end of memory, keeping
// their data. The regions that move up move first, from the highest, then those that move down,
// from the lowest, so none writes over data not yet moved.
func (m *memory) place(caps [regions]int) {
	var to [regions]int
	at := m.end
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
	need[r] = cells(g.used + n)
	if need[r] > g.cap {
		want[r] = max(need[r], 2*g.cap)
		// Where it can't double it takes half of what is left, so it still grows few times.
		least := cells(m.top + free)
		for _, c := range need {
			least += c
		}
		need[r] += max(m.most-least, 0) / 2
	}
	return m.fit(want, need, free)
}

// layOut lays out the regions of a new memory as p gives them, each empty, packed against the end
// of memory. A run lays its memory out once, before it reads a value. It reports false if the work
// arena's max can't hold what the regions need.
func (m *memory) layOut(p *plan) bool {
	below := cells(m.top)
	caps, n := &p.want, p.wants
	if below+n > m.most {
		caps, n = &p.need, p.needs
		if below+n > m.most {
			return false
		}
	}
	if !m.reach(below + n) {
		return false
	}
	at := m.end
	for r := regions - 1; r >= 0; r-- {
		at -= caps[r]
		m.regs[r] = region{at: at, cap: caps[r], need: p.need[r]}
	}
	m.stack = m.region(regStack)
	return true
}

// relay empties memory and reports whether it is laid out as p gives it in the free space of work,
// as the last check left it.
func (m *memory) relay(work *arena.Arena, p *plan) bool {
	b, lo := work.Buf(), int(work.Len())
	if m.laid != p || m.work != work || len(b) != len(m.buf) || len(b) == 0 || &b[0] != &m.buf[0] ||
		m.base != cells(lo) || m.end > (lo+len(work.Free()))/16 || m.budget != budgetOf(work) {
		return false
	}
	m.top = 16 * m.base
	for r := range m.regs {
		m.regs[r].used = 0
	}
	return true
}

// Grow makes memory the claims of a validation, from the first word of 8 bytes above the built
// values to the first region, growing the free space as any operation does.
func (m *memory) Grow(n int) ([]byte, bool) {
	at := (m.top + 7) &^ 7
	if at+n > m.floor() && !m.fit(m.caps(), m.packed(), at-m.top+n) {
		return nil, false
	}
	return m.buf[at:m.floor()], true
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
