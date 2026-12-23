package lazeprogram

import (
	"bytes"
	"encoding/binary"

	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/program"
)

// These are the kinds of frame of the walks on regFrames.
const (
	frameSeq  uint8 = iota // a pair of lists, or of maps by the entries of x, and the next item i
	frameObj               // objects of type t, at the offsets and memories y holds, by field i
	frameWalk              // an optional, list or map x of a host call's argument, and its next value i
	frameJSON              // a list or map x a JSON hole is writing, and its next item i
)

// frameCells is the cells of a frame: x, then y, then the kind in byte 0, t in bytes 4 to 8 and i
// in bytes 8 to 16.
const frameCells = 3

// frame is a record of regFrames.
type frame struct {
	kind uint8
	x, y slot
	t    uint32
	i    uint64
}

// objFrame returns the frame of objects of type t at offsets a and b of memories ma and mb.
func objFrame(t, a, b uint32, ma, mb uint8) frame {
	return frame{kind: frameObj, y: slot{uint64(a) | uint64(b)<<32, uint64(ma) | uint64(mb)<<8}, t: t}
}

// objects returns the offsets and memories of an object frame.
func (f *frame) objects() (a, b uint32, ma, mb uint8) {
	return uint32(f.y.lo), uint32(f.y.lo >> 32), uint8(f.y.b), uint8(f.y.b >> 8)
}

func (m *machine) frames() int { return m.records(regFrames, frameCells) }

// frameAt returns frame i of regFrames.
func (m *machine) frameAt(i int) frame {
	at := m.record(regFrames, frameCells, i)
	c := m.buf[at+32 : at+48]
	return frame{c[0], ld(m.buf, at), ld(m.buf, at+16), binary.LittleEndian.Uint32(c[4:]), binary.LittleEndian.Uint64(c[8:])}
}

func (m *machine) storeFrame(at int, f frame) {
	st(m.buf, at, f.x)
	st(m.buf, at+16, f.y)
	c := m.buf[at+32 : at+48]
	c[0] = f.kind
	binary.LittleEndian.PutUint32(c[4:], f.t)
	binary.LittleEndian.PutUint64(c[8:], f.i)
}

// setI sets i of frame k.
func (m *machine) setI(k int, i uint64) {
	binary.LittleEndian.PutUint64(m.buf[m.record(regFrames, frameCells, k)+40:], i)
}

// pushFrame pushes f on regFrames.
func (m *machine) pushFrame(f frame) bool {
	at, ok := m.pushRecord(regFrames, frameCells)
	if !m.fail(ok) {
		return false
	}
	m.storeFrame(at, f)
	return true
}

// truncFrames keeps the first n frames.
func (m *machine) truncFrames(n int) {
	m.setUsed(regFrames, min(m.regs[regFrames].used, 16*frameCells*n))
}

// eq returns whether x equals y, neither an error, as cel-go's types.Equal: a bool, or
// compareDepth if a comparison outside any list or map nests more than maxCompareDepth deep. A
// list or map ignores an item whose comparison nests too deeply at any depth below it, as it
// ignores errors. It walks on regFrames, without recursion.
func (m *machine) eq(x, y slot) (slot, bool) {
	// Two bools or integers of one kind, not optional, the most common, are equal if their bits are.
	if k := x.kind(); k == y.kind() && (k == kindBool || k == kindInt || k == kindUint) && x.somes()|y.somes() == 0 {
		return boolSlot(x.b == y.b), true
	}
	m.truncFrames(0)
	pair := true
	for {
		if pair {
			n := m.frames()
			eq, enter, f, ok := m.compare(x, y)
			switch {
			case !ok:
				return slot{}, false
			case !enter && !eq:
				return boolSlot(false), true
			case enter && n < maxCompareDepth:
				if !m.pushFrame(f) {
					return slot{}, false
				}
			case enter:
				// Too deep, so the innermost list or map ignores the item it is comparing.
				i := n - 1
				for i >= 0 && m.frameAt(i).kind != frameSeq {
					i--
				}
				if i < 0 {
					return errSlot(program.ErrorCompareDepth), true
				}
				m.truncFrames(i + 1)
			}
		}
		last := m.frames() - 1
		if last < 0 {
			return boolSlot(true), true
		}
		var done, unequal, ok bool
		x, y, done, unequal, ok = m.nextPair(last)
		switch {
		case !ok:
			return slot{}, false
		case unequal:
			return boolSlot(false), true
		case done:
			m.truncFrames(last)
		}
		pair = !done
	}
}

// nextPair returns the next pair of frame last, the frame on top, which moves past it, or done if
// its items are equal, or unequal at a key of one map that the other lacks. Each pair costs a
// step, then what its values cost to read.
func (m *machine) nextPair(last int) (x, y slot, done, unequal, ok bool) {
	f := m.frameAt(last)
	i := uint32(f.i)
	if f.kind == frameSeq {
		if i == f.x.a() {
			return slot{}, slot{}, true, false, true
		}
		m.setI(last, f.i+1)
		if !m.pay(1) {
			return
		}
		if k := f.x.kind(); k == kindListMem || k == kindListBuilt {
			if x, ok = m.item(f.x, i); !ok {
				return
			}
			y, ok = m.item(f.y, i)
			return x, y, false, false, ok
		}
		k := m.key(f.x, i)
		if k.tag() == kindStr && !m.payBytes(uint64(k.a())) {
			return
		}
		j, has := m.find(f.y, k)
		if !has {
			return slot{}, slot{}, false, true, true
		}
		if x, ok = m.value(f.x, i); !ok {
			return
		}
		y, ok = m.value(f.y, j)
		return x, y, false, false, ok
	}
	b := m.r.b
	n := &b.nodes[f.t]
	a, bo, ma, mb := f.objects()
	ft, o := noNode, uint32(0)
	switch {
	case n.kind == layout.NodeKindRecord || n.kind == layout.NodeKindTuple:
		if i < n.nfields {
			ft, o = b.field(f.t, i)
		}
	case i == 0:
		ft, o = b.caseOf(f.t, disc(n, m.r.mems[ma], a)), n.align
	}
	if ft == noNode {
		return slot{}, slot{}, true, false, true
	}
	m.setI(last, f.i+1)
	if !m.pay(1) {
		return
	}
	if x, ok = m.read(ma, ft, a+o, true); !ok {
		return
	}
	y, ok = m.read(mb, ft, bo+o, true)
	return x, y, false, false, ok
}

// compare returns how x and y compare without looking inside lists, maps or objects: equal or not,
// or as the items of a frame f to enter.
func (m *machine) compare(x, y slot) (eq, enter bool, f frame, ok bool) {
	k := min(x.somes(), y.somes())
	x, y = x.withSomes(x.somes()-k), y.withSomes(y.somes()-k)
	if x.somes() > 0 || y.somes() > 0 {
		return false, false, f, true
	}
	if x.isNone() || y.isNone() {
		return x.isNone() && y.isNone(), false, f, true
	}
	tx, ty := x.kind(), y.kind()
	switch {
	case tx == kindBool && ty == kindBool:
		return x.b == y.b, false, f, true
	case tx == kindStr && ty == kindStr:
		if !m.payBytes(uint64(x.a()) + uint64(y.a())) {
			return false, false, f, false
		}
		var bx, by [4]byte
		return bytes.Equal(m.text(x, &bx), m.text(y, &by)), false, f, true
	case isNumber(tx) && isNumber(ty):
		c, ok := numCmp(x, y)
		return ok && c == 0, false, f, true
	case isListKind(tx) && isListKind(ty), isMapKind(tx) && isMapKind(ty):
		if x.a() != y.a() || x.a() == 0 {
			return x.a() == y.a(), false, f, true
		}
		return false, true, frame{kind: frameSeq, x: x, y: y}, true
	case tx == kindObject && ty == kindObject && x.a() == y.a():
		t, a, b, ma, mb := x.a(), uint32(x.b), uint32(y.b), x.mem(), y.mem()
		n := &m.r.b.nodes[t]
		switch n.kind {
		case layout.NodeKindFlags:
			return le(m.r.mems[ma], a, n.size) == le(m.r.mems[mb], b, n.size), false, f, true
		case layout.NodeKindVariant, layout.NodeKindResult:
			d := disc(n, m.r.mems[ma], a)
			switch {
			case d != disc(n, m.r.mems[mb], b):
				return false, false, f, true
			case m.r.b.caseOf(t, d) == noNode:
				return true, false, f, true
			}
		default:
			if n.nfields == 0 {
				return true, false, f, true
			}
		}
		return false, true, objFrame(t, a, b, ma, mb), true
	}
	return false, false, f, true
}

func isNumber(k uint8) bool   { return k == kindInt || k == kindUint || k == kindDouble }
func isListKind(k uint8) bool { return k == kindListMem || k == kindListBuilt }
func isMapKind(k uint8) bool  { return k == kindMapMem || k == kindMapBuilt }
