package lazeprogram

import (
	"encoding/binary"
	"math"

	"laze.build/laze"
	"laze.build/laze/internal/program"
)

// slot is a value on the machine, 16 bytes with no pointers (spec/program.md Values). Its low word
// holds the kind in bits 0 to 7, the mark in bits 8 to 15, somes in bits 16 to 31 and a in bits 32
// to 63, as a cell of memory holds it, little-endian.
//
// The mark's bit 0 marks a value partway along a chain that passed an optional step, and bits 1 to
// 4 hold the memory of a list, map or object in memory. An error keeps its code in the mark and the
// kind of its detail in somes. Otherwise somes is the number of optional.of wrappers around the
// value.
type slot struct{ lo, b uint64 }

// These are the kinds of a slot.
const (
	kindEmpty uint8 = iota // no value: a slot not stored to
	kindBool
	kindInt
	kindUint
	kindDouble
	kindStr       // a: byte length; b: offset, or up to 4 bytes inline, and the space in the high 32
	kindListMem   // a: length; b: pointer, and the element's global id in the high 32
	kindListBuilt // a: length; b: the cell of its block
	kindMapMem    // a: entry count; b: pointer, and the entry's global id in the high 32
	kindMapBuilt  // a: entry count; b: the cell of its block
	kindObject    // a: global id; b: offset
	kindNone
	kindError
	kindOptional // not a kind: what tag gives an optional value
)

// These are the spaces a string's bytes are in.
const (
	spaceMems    = 10 // memories 0 to 9 of a run: memory i is space i
	spaceText    = 10 // the run's memory, where it builds strings
	spaceInline  = 11 // the slot itself, little-endian in the low 32 bits of b
	spaceProgram = 12 // the program arena of loaded bundle 0; bundle k's is 12 + k
)

// header is the bit of the mark of a list or map in memory that says the low half of b is the
// offset of its header, a pointer and a count, and not of its elements. A list of a fixed length,
// or bytes a render was given, has no header.
const header = 0x20

// canonicalNaN is the bits every NaN takes.
const canonicalNaN = 0x7ff8000000000000

func mk(kind, mark uint8, somes uint16, a uint32, b uint64) slot {
	return slot{uint64(kind) | uint64(mark)<<8 | uint64(somes)<<16 | uint64(a)<<32, b}
}

func (s slot) kind() uint8     { return uint8(s.lo) }
func (s slot) mark() uint8     { return uint8(s.lo >> 8) }
func (s slot) somes() uint16   { return uint16(s.lo >> 16) }
func (s slot) a() uint32       { return uint32(s.lo >> 32) }
func (s slot) double() float64 { return math.Float64frombits(s.b) }

// mem returns the memory of a list, map or object in memory.
func (s slot) mem() uint8 { return s.mark() >> 1 & 15 }

func (s slot) withMark(m uint8) slot {
	return slot{s.lo&^(0xff<<8) | uint64(m)<<8, s.b}
}

func (s slot) withSomes(n uint16) slot {
	return slot{s.lo&^(0xffff<<16) | uint64(n)<<16, s.b}
}

func (s slot) withA(a uint32) slot { return slot{uint64(uint32(s.lo)) | uint64(a)<<32, s.b} }

var (
	emptySlot = slot{}
	noneSlot  = mk(kindNone, 0, 0, 0, 0)
)

func boolSlot(v bool) slot   { return slot{uint64(kindBool), b2u(v)} }
func intSlot(v int64) slot   { return slot{uint64(kindInt), uint64(v)} }
func uintSlot(v uint64) slot { return slot{uint64(kindUint), v} }

func doubleSlot(v float64) slot {
	if v != v {
		return slot{uint64(kindDouble), canonicalNaN}
	}
	return slot{uint64(kindDouble), math.Float64bits(v)}
}

func strSlot(space uint64, off, n uint32) slot {
	return mk(kindStr, 0, 0, n, space<<32|uint64(off))
}

func errSlot(code program.Error) slot { return mk(kindError, uint8(code), 0, 0, 0) }

// errAt is an error with a detail: the kind of the detail, and its a and b.
func errAt(code program.Error, detail uint16, a uint32, b uint64) slot {
	return mk(kindError, uint8(code), detail, a, b)
}

// tag returns the kind, or kindOptional for an optional value.
func (s slot) tag() uint8 {
	k := s.kind()
	if k != kindError && (s.somes() > 0 || k == kindNone) {
		return kindOptional
	}
	return k
}

func (s slot) isError() bool { return s.kind() == kindError }

// is reports whether s is the bool v.
func (s slot) is(v bool) bool { return uint32(s.lo)&0xffff00ff == uint32(kindBool) && s.b == b2u(v) }

// isNone reports whether s is optional.none().
func (s slot) isNone() bool { return uint32(s.lo)&0xffff00ff == uint32(kindNone) }

// code returns the error code of an error.
func (s slot) code() program.Error { return program.Error(s.mark()) }

func b2u(v bool) uint64 {
	if v {
		return 1
	}
	return 0
}

// ld returns the slot in the cell at byte at of b.
func ld(b []byte, at int) slot {
	c := b[at : at+16]
	return slot{binary.LittleEndian.Uint64(c), binary.LittleEndian.Uint64(c[8:])}
}

// st stores s in the cell at byte at of b.
func st(b []byte, at int, s slot) {
	c := b[at : at+16]
	binary.LittleEndian.PutUint64(c, s.lo)
	binary.LittleEndian.PutUint64(c[8:], s.b)
}

// MaxDepth is the most Limits.Depth may be.
const MaxDepth = 256

// These are why a run stopped short of a result.
const (
	stopNone    uint8 = iota
	stopCost          // the steps limit
	stopMemory        // the bytes limit
	stopArena         // the work arena can't hold what the run needs
	stopCall          // member m.host of a set's hosts, called at m.pos, failed with m.code and m.msg
	stopRender        // a render stopped with m.msg at the instruction running
	stopAt            // a render stopped with m.msg at source position m.pos
	stopRefused       // a sink failed with m.err, or a check's caller took no more violations
)

// pay pays n steps, or stops with cost_limit without paying.
func (m *machine) pay(n uint64) bool {
	s := m.steps + n
	if s < m.steps || s > m.limits.Steps {
		m.stop = stopCost
		return false
	}
	m.steps = s
	return true
}

// payBytes pays a step per 64 bytes of n.
func (m *machine) payBytes(n uint64) bool { return m.pay(n/64 + b2u(n%64 != 0)) }

// alloc pays n bytes of new storage, or stops with memory_limit without paying.
func (m *machine) alloc(n uint64) bool {
	s := m.bytes + n
	if s < m.bytes || s > m.limits.Bytes {
		m.stop = stopMemory
		return false
	}
	m.bytes = s
	return true
}

// out pays for building a string of n bytes: a step per 64 bytes, and its bytes.
func (m *machine) out(n uint64) bool { return m.payBytes(n) && m.alloc(8+n) }

// some returns s in one more optional, or stops with cost_limit if it is in as many as a slot
// counts.
func (m *machine) some(s slot) (slot, bool) {
	if s.somes() == math.MaxUint16 {
		m.stop = stopCost
		return slot{}, false
	}
	return slot{s.lo + 1<<16, s.b}, true
}

// limit counts what is spent from here on, within l, with bytes at most laze.MaxLimitBytes.
func (m *machine) limit(l laze.Limits) {
	l.Bytes = min(l.Bytes, laze.MaxLimitBytes)
	m.limits, m.steps, m.bytes, m.most = l, 0, 0, 0
}

// limited returns the limit that stopped the run, or "" if something else did.
func (m *machine) limited() laze.Limit {
	switch m.stop {
	case stopCost:
		return laze.CostLimit
	case stopMemory:
		return laze.MemoryLimit
	}
	return ""
}

// spent returns what the run spent.
func (m *machine) spent() laze.Spent { return laze.Spent{Steps: m.steps, Bytes: max(m.bytes, m.most)} }

// reset empties the built values and the bytes counter. Results of earlier runs are no longer
// valid.
func (m *machine) reset() {
	m.clear()
	m.most, m.bytes = max(m.most, m.bytes), 0
}
