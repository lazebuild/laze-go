package lazeprogram

import (
	"bytes"

	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/program"
)

// These are the kinds of frame of a walk.
const (
	frameSeq    uint8 = iota // a pair of lists, or of maps by the entries of x, and the next item i
	frameObj                 // objects of type t, at the offsets and memories y holds, by field i
	frameWalk                // an optional, list or map x of a host call's argument, and its next value i
	frameEncode              // a list or map x that is written as data node t at y, and its next value i
	frameJSON                // a list or map x a JSON hole is writing, and its next item i
)

// frame is a list, a map, an optional or a pair of objects that a walk is in.
type frame struct {
	kind uint8
	x, y slot
	t    uint32
	i    uint64
}

// frameSlots is the slots of a frame: x, y, and in the last the kind and t, and i.
const frameSlots = 3

// objFrame returns the frame of objects of type t at offsets a and b of memories ma and mb.
func objFrame(t, a, b uint32, ma, mb uint8) frame {
	return frame{kind: frameObj, y: slot{uint64(a) | uint64(b)<<32, uint64(ma) | uint64(mb)<<8}, t: t}
}

// objects returns the offsets and memories of an object frame.
func (f *frame) objects() (a, b uint32, ma, mb uint8) {
	return uint32(f.y.lo), uint32(f.y.lo >> 32), uint8(f.y.b), uint8(f.y.b >> 8)
}

// startWalk starts a walk, which has no frames. They go on the slot stack, past the frame of the func running.
func (m *machine) startWalk() {
	fu := &m.r.p.funcs[m.fn]
	m.walk, m.frames = m.locals+int(fu.locals+fu.stack)+callSlots, 0
}

// frameAt returns frame i of the walk.
func (m *machine) frameAt(i int) frame {
	at := m.walk + frameSlots*i
	c := m.get(at + 2)
	return frame{uint8(c.lo), m.get(at), m.get(at + 1), uint32(c.lo >> 32), c.b}
}

// setI sets i of frame k.
func (m *machine) setI(k int, i uint64) {
	at := m.walk + frameSlots*k + 2
	m.set(at, slot{m.get(at).lo, i})
}

// pushFrame pushes f on the frames of the walk.
func (m *machine) pushFrame(f frame) bool {
	at := m.walk + frameSlots*m.frames
	if !m.grow(at + frameSlots) {
		return false
	}
	m.set(at, f.x)
	m.set(at+1, f.y)
	m.set(at+2, slot{uint64(f.kind) | uint64(f.t)<<32, f.i})
	m.frames++
	return true
}

// eq returns whether x equals y, neither an error, as cel-go's types.Equal: a bool, or
// compareDepth if a comparison outside any list or map nests more than maxCompareDepth deep. A
// list or map ignores an item whose comparison nests too deeply at any depth below it, as it
// ignores errors. It keeps the values that it is in on a stack of frames, without recursion.
func (m *machine) eq(x, y slot) (slot, bool) {
	// Two bools or integers of one kind, not optional, the most common, are equal if their bits are.
	if k := x.kind(); k == y.kind() && (k == kindBool || k == kindInt || k == kindUint) && x.somes()|y.somes() == 0 {
		return boolSlot(x.b == y.b), true
	}
	m.startWalk()
	pair := true
	for {
		if pair {
			n := m.frames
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
				m.frames = i + 1
			}
		}
		last := m.frames - 1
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
			m.frames = last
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
	n := &m.r.nodes[f.t]
	a, bo, ma, mb := f.objects()
	ft, o := noNode, uint32(0)
	switch {
	case n.kind == layout.NodeKindRecord || n.kind == layout.NodeKindTuple:
		if i < uint32(len(n.fields)) {
			ft, o = n.fields[i].node, n.fields[i].offset
		}
	case i == 0:
		ft, o = n.cases[disc(n, m.mems[ma], a)], n.align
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
		n := &m.r.nodes[t]
		switch n.kind {
		case layout.NodeKindFlags:
			return le(m.mems[ma], a, n.size) == le(m.mems[mb], b, n.size), false, f, true
		case layout.NodeKindVariant, layout.NodeKindResult:
			d := disc(n, m.mems[ma], a)
			switch {
			case d != disc(n, m.mems[mb], b):
				return false, false, f, true
			case n.cases[d] == noNode:
				return true, false, f, true
			}
		default:
			if len(n.fields) == 0 {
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
