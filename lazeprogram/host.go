package lazeprogram

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/layout"
)

// payArg walks s, an argument of a call whose param is of data node d, and pays for passing it (laze
// spec/program.md Host calls): a step for each value in it, a step per 64 bytes of each string, and for each
// object what payPassed takes. A list or map in memory of the param's elements pays that too, and is not entered.
func (m *machine) payArg(s slot, d uint32) bool {
	// width is the number of values in s that the walk goes into.
	width := func(s slot) uint64 {
		switch s.tag() {
		case kindOptional:
			return b2u(!s.isNone())
		case kindListMem, kindListBuilt:
			return uint64(s.a())
		case kindMapMem, kindMapBuilt:
			return 2 * uint64(s.a())
		}
		return 0
	}
	m.startWalk()
	if !m.pay(1) {
		return false
	}
	b := m.r.b
	if n := &b.nodes[d]; n.kind == layout.NodeKindList && s.tag() == kindListMem || n.kind == layout.NodeKindMap && s.tag() == kindMapMem {
		if uint32(s.b>>32) == b.elem(d) {
			return m.payPassed(d, m.inMemory(s))
		}
	}
	for {
		ok := true
		switch s.tag() {
		case kindStr:
			ok = m.payBytes(uint64(s.a()))
		case kindObject:
			ok = m.payPassed(s.a(), laze.Arg{Arena: m.arenas[s.mem()], Bits: s.b})
		default:
			// The checker gives an argument at most maxCompareDepth levels.
			ok = width(s) == 0 || m.pushFrame(frame{kind: frameWalk, x: s})
		}
		if !ok {
			return false
		}
		last := m.frames - 1
		for last >= 0 && m.frameAt(last).i == width(m.frameAt(last).x) {
			last--
		}
		m.frames = last + 1
		if last < 0 {
			return true
		}
		f := m.frameAt(last)
		m.setI(last, f.i+1)
		if !m.pay(1) {
			return false
		}
		switch i := uint32(f.i); {
		case f.x.tag() == kindOptional:
			s = f.x.withSomes(f.x.somes() - 1)
		case !isMapKind(f.x.kind()):
			s, ok = m.item(f.x, i)
		case i%2 == 0:
			s = m.key(f.x, i/2)
		default:
			s, ok = m.value(f.x, i/2)
		}
		if !ok {
			return false
		}
	}
}

// callee is a func that a set calls: the implementation, the member's index in its interface, the
// global ids of the member's params before its sinks and of its result as the set's interface declares
// them, how each of those params and the result passes, how many params it has with its sinks, and its name as
// an error gives it, such as "site.price". The result is noNode for a func that renders.
type callee struct {
	impl   laze.Implementation
	member uint32
	params []uint32
	passes []laze.Pass
	total  uint32
	result uint32
	pass   laze.Pass
	name   string
}

// payPassed pays for x, an argument or a result of type d: a step for each byte of its regions, which bounds the
// walk of its values, and one per 1024 bytes that they span, which bounds the marks of a validation.
func (m *machine) payPassed(d uint32, x laze.Arg) bool {
	size, span, err := m.r.b.typeOf(d).Measure(m.arenas[self], x)
	return m.fail(err == nil) && m.pay(size+(span+1023)/1024)
}

// inMemory returns the list or map in memory s as an argument.
func (m *machine) inMemory(s slot) laze.Arg {
	return laze.Arg{Arena: m.arenas[s.mem()], Bits: uint64(m.start(s)) | uint64(s.a())<<32}
}

// callFail stops the run at host call h from source position pos, with code and message.
func (m *machine) callFail(code, message string) bool {
	m.stop, m.code, m.msg = stopCall, code, message
	return false
}

// callHost makes the host call the run paused at, from ctx, and returns its result. args is room for its arguments.
// Each argument is walked, and pays for its values. Those that are not in memory are written to the arena, and the
// implementation adds its result there and takes steps from it. A func that renders writes into the output
// if the call streams, and its result is then an empty string. Else its text is gathered in the arena.
func (m *machine) callHost(ctx context.Context, callees []callee, args *[laze.MaxParams]laze.Arg) (slot, bool) {
	q, o := &m.paused, &m.render
	m.host, m.pos = q.host, q.offset
	c := &callees[q.host]
	stream := q.stream && o.held == 0 && c.result == noNode
	if stream && !m.pass() {
		return slot{}, false
	}
	for i := range q.args {
		if !m.payArg(m.get(q.sp+i), m.r.b.data[c.params[i]]) {
			return slot{}, false
		}
	}
	m.lend()
	a, start := m.arenas[self], m.a.Len()
	for i := range q.args {
		if !m.arg(&args[i], c, i, m.get(q.sp+i)) {
			return slot{}, false
		}
	}
	if c.result != noNode {
		bits, err := laze.Call(ctx, a, c.impl, c.member, args[:c.total])
		if err != nil {
			return slot{}, m.callError(err)
		}
		return m.result(c, start, bits)
	}
	if n := q.args + 1; uint32(n) < c.total {
		args[n] = laze.Arg{Stream: o.reports}
	}
	var outer arena.Text
	if stream {
		args[q.args] = laze.Arg{Stream: o.out}
	} else {
		outer = m.hold()
		args[q.args] = laze.Arg{Stream: o.text}
	}
	end := m.a.Len()
	if _, err := laze.Call(ctx, a, c.impl, c.member, args[:c.total]); err != nil {
		return slot{}, m.callError(err)
	}
	if !stream {
		end += o.text.N
	}
	if m.a.Len() != end {
		// The func left values of its own, which stay.
		m.base = m.a.Len()
	}
	if stream {
		return strSlot(self, 0, 0), true
	}
	s, ok := m.release(outer)
	if !ok {
		return slot{}, false
	}
	if !utf8.Valid(m.text(s, nil)) {
		return slot{}, m.callFail("call_failed", "it wrote text that is not UTF-8")
	}
	return s, m.pay(1) && m.payBytes(uint64(s.a()))
}

// callError stops the run for err, the error of a host call, and returns false.
func (m *machine) callError(err error) bool {
	m.err = err
	switch {
	case errors.Is(err, laze.ErrTooLarge):
		return m.fail(false)
	case errors.Is(err, laze.ErrCostLimit):
		m.stop = stopCost
		return false
	}
	ce, ok := errors.AsType[*laze.CallError](err)
	switch {
	case !ok || ce.Code == "refused":
		return m.callFail("call_failed", err.Error())
	case ce.Code == "busy":
		return m.callFail(ce.Code, "the implementation is in another call")
	}
	return m.callFail(ce.Code, ce.Message)
}

// arg sets x, argument i of a call of c, from s, a value of its param's type (spec/template.md Calls).
// A string in memory, or an object or a list or map in memory of the param's type, passes in place.
// Another value is written to the arena.
func (m *machine) arg(x *laze.Arg, c *callee, i int, s slot) bool {
	b := m.r.b
	d := b.data[c.params[i]]
	var code, msg string
	switch n := &b.nodes[d]; c.passes[i] {
	case laze.PassBits:
		*x = laze.Arg{}
		x.Bits, code, msg = m.scalarBits(s, d)
	case laze.PassRange:
		switch {
		case s.kind() == kindStr:
			return m.textArg(x, s)
		case (s.kind() == kindListMem || s.kind() == kindMapMem) && uint32(s.b>>32) == b.elem(d):
			*x = m.inMemory(s)
			return true
		}
		var v laze.View
		if v, code, msg = m.encode(s, d); code == "" && m.stop == stopNone {
			*x = v.List(0).Arg()
		}
	default:
		if n.kind == layout.NodeKindBox {
			d = b.elem(d)
		}
		v, ok := m.inPlace(s, d)
		if !ok {
			v, code, msg = m.encode(s, d)
		}
		*x = v.Arg()
	}
	if code != "" {
		return m.callFail(code, "argument "+strconv.Itoa(i+1)+": "+msg)
	}
	return m.stop == stopNone
}

// textArg sets x to the string s, whose bytes it writes to the arena if its slot holds them.
func (m *machine) textArg(x *laze.Arg, s slot) bool {
	n := uint64(s.a()) << 32
	switch sp := s.b >> 32; {
	case sp < spaceMems:
		*x = laze.Arg{Arena: m.arenas[sp], Bits: uint64(uint32(s.b)) | n}
	case sp == spaceInline:
		at, ok := m.a.Alloc(4, 1)
		if !m.fail(ok) {
			return false
		}
		binary.LittleEndian.PutUint32(m.buf[at:], uint32(s.b))
		*x = laze.Arg{Arena: m.arenas[self], Bits: uint64(at) | n}
	case sp == m.r.p.space:
		*x = laze.Arg{Arena: m.r.p.view.VIEW.Arena, Bits: uint64(uint32(s.b)) | n}
	default:
		*x = laze.Arg{Arena: m.r.b.programs[sp-spaceProgram].view.VIEW.Arena, Bits: uint64(uint32(s.b)) | n}
	}
	return true
}

// inPlace returns the value s is in memory, if it is a value of data node d there: an object of
// d, or a list in memory of d's length and elements.
func (m *machine) inPlace(s slot, d uint32) (laze.View, bool) {
	b := m.r.b
	n := &b.nodes[d]
	switch s.kind() {
	case kindObject:
		if s.a() != d {
			return laze.View{}, false
		}
	case kindListMem, kindMapMem:
		want := layout.NodeKindList
		if s.kind() == kindMapMem {
			want = layout.NodeKindMap
		}
		fixed := n.length > 0
		if n.kind != want || uint32(s.b>>32) != b.elem(d) || fixed == (s.mark()&header != 0) || fixed && n.length != s.a() {
			return laze.View{}, false
		}
	default:
		return laze.View{}, false
	}
	return laze.View{Arena: m.arenas[s.mem()], Offset: uint32(s.b)}, true
}

// look returns item i of the list s, or with a map, its key i / 2 or value, by i's parity, without
// paying for it.
func (m *machine) look(s slot, i uint32) (slot, bool) {
	switch s.kind() {
	case kindListBuilt, kindMapBuilt:
		return m.slot(int(s.b) + 1 + int(i)), true
	}
	var t, off uint32
	if s.kind() == kindListMem {
		t, off = m.elem(s, i)
	} else {
		t, off = m.part(s, i/2, i%2)
	}
	v, somes, _ := m.peek(s.mem(), t, off)
	return v.withSomes(uint16(somes)), true
}

// scalarBits returns the bits of s as a scalar of data node d, or the code and message of why it
// is not one.
func (m *machine) scalarBits(s slot, d uint32) (bits uint64, code, msg string) {
	n := &m.r.b.nodes[d]
	inRange := func(v int64, lo, hi int64) (uint64, string, string) {
		if v < lo || v > hi {
			return 0, "argument_range", strconv.FormatInt(v, 10) + " is not a " + n.kind.String()
		}
		return uint64(v), "", ""
	}
	uRange := func(v, hi uint64) (uint64, string, string) {
		if v > hi {
			return 0, "argument_range", strconv.FormatUint(v, 10) + " is not a " + n.kind.String()
		}
		return v, "", ""
	}
	switch n.kind {
	case layout.NodeKindBool:
		return s.b, "", ""
	case layout.NodeKindS8:
		return inRange(int64(s.b), math.MinInt8, math.MaxInt8)
	case layout.NodeKindS16:
		return inRange(int64(s.b), math.MinInt16, math.MaxInt16)
	case layout.NodeKindS32:
		return inRange(int64(s.b), math.MinInt32, math.MaxInt32)
	case layout.NodeKindU8:
		return uRange(s.b, math.MaxUint8)
	case layout.NodeKindU16:
		return uRange(s.b, math.MaxUint16)
	case layout.NodeKindU32:
		return uRange(s.b, math.MaxUint32)
	case layout.NodeKindF32:
		return uint64(math.Float32bits(float32(s.double()))), "", ""
	case layout.NodeKindChar:
		var buf [4]byte
		t := m.text(s, &buf)
		r, size := utf8.DecodeRune(t)
		if len(t) == 0 || size != len(t) {
			return 0, "argument_range", htmlescape.Quote(excerpt(t)) + " is not a " + n.kind.String()
		}
		return uint64(r), "", ""
	case layout.NodeKindEnum:
		var buf, nb [4]byte
		t := m.text(s, &buf)
		for i := range n.length {
			if string(m.text(m.r.b.name(d, i), &nb)) == string(t) {
				return uint64(i), "", ""
			}
		}
		return 0, "argument_range", htmlescape.Quote(excerpt(t)) + " is not a " + n.kind.String()
	case layout.NodeKindFlags:
		return le(m.mems[s.mem()], uint32(s.b), n.size), "", ""
	}
	// An s64, u64 or f64, whose bits are the slot's.
	return s.b, "", ""
}

// excerpt returns t for an error, or its start if it is long, since its sender chose its length.
func excerpt(t []byte) []byte {
	end := 64
	if len(t) <= end {
		return t
	}
	// A rune is at most 4 bytes.
	for end > 61 && !utf8.RuneStart(t[end]) {
		end--
	}
	return append(t[:end:end], "..."...)
}

// result returns the slot of the result of a call of c that bits hold. A value in memory is then one of the
// built values. Anything else gives back what the call added to the arena from start on, but the text of a
// string, which moves down.
func (m *machine) result(c *callee, start uint32, bits uint64) (slot, bool) {
	d := m.r.b.data[c.result]
	x := laze.Arg{Arena: m.arenas[self], Bits: bits}
	if c.pass == laze.PassBits {
		m.a.Truncate(start)
	}
	s, somes, ok := m.passed(self, d, c.pass, x)
	switch {
	case !ok || !m.pay(uint64(somes)+1):
		return slot{}, false
	case somes > math.MaxUint16:
		m.stop = stopCost
		return slot{}, false
	}
	s = s.withSomes(uint16(somes))
	switch s.kind() {
	case kindListMem, kindMapMem, kindObject:
		return s, m.payPassed(c.result, x)
	}
	m.a.Truncate(start)
	if s.kind() != kindStr {
		return s, true
	}
	if at, n, low := uint32(s.b), s.a(), m.a.Len(); s.b>>32 == self {
		// The text stays in place if it is one of the values that stay.
		if at > low {
			copy(m.buf[low:], m.buf[at:][:n])
			s.b -= uint64(at - low)
			at = low
		}
		m.a.SetLen(max(low, at+n))
	}
	return s, m.payBytes(uint64(s.a()))
}

// passed returns the value of data node d that x, valid, passes as pass, in memory k, and how many optionals
// are around it, for which it pays nothing.
func (m *machine) passed(k uint8, d uint32, pass laze.Pass, x laze.Arg) (s slot, somes uint32, ok bool) {
	b := m.r.b
	if pass == laze.PassPlace {
		if b.nodes[d].kind == layout.NodeKindBox {
			d = b.elem(d)
		}
		s, somes, _ = m.peek(k, d, x.View().Offset)
		return s, somes, true
	}
	l := x.List()
	switch b.nodes[d].kind {
	case layout.NodeKindFlags:
		// Flags are an object, which is read in memory.
		at, ok := m.a.Alloc(8, 8)
		if !m.fail(ok) {
			return slot{}, 0, false
		}
		binary.LittleEndian.PutUint64(m.buf[at:], x.Bits)
		return mk(kindObject, self<<1, 0, d, uint64(at)), 0, true
	case layout.NodeKindString, layout.NodeKindTrusted:
		return strSlot(uint64(k), l.Offset(), l.Len()), 0, true
	case layout.NodeKindList:
		return mk(kindListMem, k<<1, 0, l.Len(), uint64(b.elem(d))<<32|uint64(l.Offset())), 0, true
	case layout.NodeKindMap:
		return mk(kindMapMem, k<<1, 0, l.Len(), uint64(b.elem(d))<<32|uint64(l.Offset())), 0, true
	}
	return scalarSlot(b, d, x.Bits), 0, true
}

// encode writes s to the arena as a value of data node d, and returns its view, or the code and message
// of why it is not one (spec/template.md Calls). If the arena has no room, it stops the machine with
// stopArena. An object in it is copied, with all it points to.
func (m *machine) encode(s slot, d uint32) (laze.View, string, string) {
	b, w := m.r.b, m.a
	root, ok := w.Alloc(b.nodes[d].size, b.nodes[d].align)
	if !m.fail(ok) {
		return laze.View{}, "", ""
	}
	// A frame has the list or map, its data node, where its items are, and its next item.
	m.startWalk()
	next, nd, noff, has := s, d, root, true
	for {
		if !has {
			if m.frames == 0 {
				return laze.View{Arena: m.arenas[self], Offset: root}, "", ""
			}
			f := m.frameAt(m.frames - 1)
			j, isMap := uint32(f.i), b.nodes[f.t].kind == layout.NodeKindMap
			if j == f.x.a()<<b2u(isMap) {
				m.frames--
				continue
			}
			m.setI(m.frames-1, f.i+1)
			next, _ = m.look(f.x, j)
			nd, noff, has = b.elem(f.t), uint32(f.y.lo), true
			if size := b.nodes[nd].size; isMap {
				field, off := b.field(nd, j%2)
				nd, noff = field, noff+j/2*size+off
			} else {
				noff += j * size
			}
			continue
		}
		has = false
		v, d, off := next, nd, noff
		n := &b.nodes[d]
		mem := m.buf
		switch k := n.kind; {
		case k <= layout.NodeKindChar || k == layout.NodeKindEnum:
			bits, code, msg := m.scalarBits(v, d)
			if code != "" {
				return laze.View{}, code, msg
			}
			for i := range n.size {
				mem[off+i] = uint8(bits >> (8 * i))
			}
		case k == layout.NodeKindString || k == layout.NodeKindTrusted:
			var buf [4]byte
			t := m.text(v, &buf)
			at, ok := w.Alloc(uint32(len(t)), 1)
			if !m.fail(ok) {
				return laze.View{}, "", ""
			}
			if len(t) == 0 {
				at = 1
			}
			copy(mem[at:], t)
			binary.LittleEndian.PutUint32(mem[off:], at)
			binary.LittleEndian.PutUint32(mem[off+4:], uint32(len(t)))
		case k == layout.NodeKindOption:
			set := uint8(1)
			if v.tag() == kindOptional {
				if v.isNone() {
					set = 0
				} else {
					next, has = v.withSomes(v.somes()-1), true
				}
			} else {
				next, has = v, true
			}
			mem[off] = set
			nd, noff = b.elem(d), off+n.align
		case k == layout.NodeKindBox:
			e := b.elem(d)
			at, ok := w.Alloc(b.nodes[e].size, b.nodes[e].align)
			if !m.fail(ok) {
				return laze.View{}, "", ""
			}
			binary.LittleEndian.PutUint32(m.buf[off:], at)
			next, nd, noff, has = v, e, at, true
		case k == layout.NodeKindList && (v.kind() == kindListMem || v.kind() == kindListBuilt),
			k == layout.NodeKindMap && (v.kind() == kindMapMem || v.kind() == kindMapBuilt):
			e := b.elem(d)
			en := &b.nodes[e]
			count := v.a()
			if n.length > 0 && count != n.length {
				return laze.View{}, "argument_range", "a list of " + strconv.FormatUint(uint64(count), 10) + " is not a list of " + strconv.FormatUint(uint64(n.length), 10)
			}
			at := off
			if n.length == 0 {
				var ok bool
				if at, ok = w.Alloc(count*en.size, en.align); !m.fail(ok) {
					return laze.View{}, "", ""
				}
				if count == 0 {
					at = en.align
				}
				binary.LittleEndian.PutUint32(m.buf[off:], at)
				binary.LittleEndian.PutUint32(m.buf[off+4:], count)
			}
			if (v.kind() == kindListMem || v.kind() == kindMapMem) && uint32(v.b>>32) == e {
				// Elements of one layout copy as they are, with what they point to.
				start := m.start(v)
				if en.kind == layout.NodeKindU8 {
					copy(m.buf[at:], m.mems[v.mem()][start:start+count])
					break
				}
				for j := range count {
					src := laze.Value{Type: b.typeOf(e), View: laze.View{Arena: m.arenas[v.mem()], Offset: start + j*en.size}}
					if err := laze.CopyAt(laze.View{Arena: m.arenas[self], Offset: at + j*en.size}, src); !m.fail(err == nil) {
						return laze.View{}, "", ""
					}
				}
				break
			}
			if !m.pushFrame(frame{kind: frameEncode, x: v, y: slot{lo: uint64(at)}, t: d}) {
				return laze.View{}, "", ""
			}
		case v.kind() == kindObject && v.a() == d:
			src := laze.Value{Type: b.typeOf(v.a()), View: laze.View{Arena: m.arenas[v.mem()], Offset: uint32(v.b)}}
			if err := laze.CopyAt(laze.View{Arena: m.arenas[self], Offset: off}, src); !m.fail(err == nil) {
				return laze.View{}, "", ""
			}
		default:
			return laze.View{}, "argument_range", "a value is not of type " + n.kind.String()
		}
	}
}
