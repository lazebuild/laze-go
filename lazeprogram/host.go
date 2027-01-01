package lazeprogram

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"unicode/utf8"

	"laze.build/laze"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/layout"
)

// callee is a member that a set uses: the implementation, and the index of the member in its interface.
type callee struct {
	impl   laze.Implementation
	member uint32
}

// alloc adds size zeroed bytes to the arena's values, and pays for them.
func (m *machine) alloc(size, align uint32) (uint32, bool) {
	if !m.payBytes(uint64(size)) {
		return 0, false
	}
	at, ok := m.a.Alloc(size, align)
	return at, m.fail(ok)
}

// copyAt copies x, a value of data node d in memory, to its place at off in the arena.
func (m *machine) copyAt(off, d uint32, x laze.Arg) bool {
	err := m.r.typeOf(d).CopyAt(laze.View{Arena: m.arenas[self], Offset: off}, x)
	return m.paid(err != laze.ErrCostLimit) && m.fail(err == nil)
}

// inMemory returns the list or map in memory s as an argument.
func (m *machine) inMemory(s slot) laze.Arg {
	return laze.Arg{Arena: m.arenas[s.mem()], Bits: uint64(m.start(s)) | uint64(s.a())<<32}
}

// callFail stops the run at the host call that it paused for, with code and message.
func (m *machine) callFail(code, message string) bool {
	m.stop, m.code, m.msg = stopCall, code, message
	return false
}

// callHost makes the host call the run paused at, from ctx, and returns its result. args is room for its arguments.
// Those that are not in memory are written to the arena, and the implementation adds its result there and takes steps
// from it. The check that the call makes pays for the bytes of the arguments and the result. A func that renders
// writes into the output if the call streams, and its result is then an empty string. Else its text is gathered in
// the arena.
func (m *machine) callHost(ctx context.Context, callees []callee, args *[laze.MaxParams]laze.Arg) (slot, bool) {
	q, o := &m.paused, &m.render
	c, f := &callees[q.host], &m.r.p.hosts[q.host]
	renders := f.result.node == noNode
	stream := q.stream && m.held == 0 && renders
	if stream && !m.pass() {
		return slot{}, false
	}
	m.lend()
	a, start := m.arenas[self], m.a.Len()
	for i, p := range f.params {
		if !m.arg(&args[i], p, i, m.get(q.sp+i)) {
			return slot{}, false
		}
	}
	if !renders {
		bits, err := laze.Call(ctx, a, c.impl, c.member, args[:f.total])
		if err != nil {
			return slot{}, m.callError(err)
		}
		return m.result(f.result, start, bits)
	}
	out := len(f.params)
	if n := out + 1; uint32(n) < f.total {
		args[n] = laze.Arg{Stream: o.reports}
	}
	if stream {
		args[out] = laze.Arg{Stream: o.out}
		if _, err := laze.Call(ctx, a, c.impl, c.member, args[:f.total]); err != nil {
			return slot{}, m.callError(err)
		}
		return strSlot(self, 0, 0), true
	}
	from, ok := m.hold()
	if !ok {
		return slot{}, false
	}
	text := m.room()
	args[out] = laze.Arg{Stream: text}
	if _, err := laze.Call(ctx, a, c.impl, c.member, args[:f.total]); err != nil {
		return slot{}, m.callError(err)
	}
	m.piece = m.piece[:from+len(text.B)]
	s, ok := m.release(from)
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

// arg sets x, argument i of a call, from s, a value of the type of its param p (spec/template.md Calls).
// A string, or an object or a list or map in memory of the param's type, passes in place. Another value is written to
// the arena. It pays a step, and for what encode does.
func (m *machine) arg(x *laze.Arg, p param, i int, s slot) bool {
	if !m.pay(1) {
		return false
	}
	d := p.node
	n := &m.r.nodes[d]
	var code, msg string
	switch p.pass {
	case laze.PassBits:
		*x = laze.Arg{}
		x.Bits, code, msg = m.scalarBits(s, d)
	case laze.PassRange:
		switch {
		case s.kind() == kindStr:
			return m.textArg(x, s)
		case (s.kind() == kindListMem || s.kind() == kindMapMem) && uint32(s.b>>32) == n.elem:
			*x = m.inMemory(s)
			return true
		}
		var v laze.View
		if v, code, msg = m.encode(s, d); code == "" && m.stop == stopNone {
			*x = v.List(0).Arg()
		}
	default:
		if n.kind == layout.NodeKindBox {
			d = n.elem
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
		*x = laze.Arg{Arena: m.r.programs[sp-spaceProgram].view.VIEW.Arena, Bits: uint64(uint32(s.b)) | n}
	}
	return true
}

// inPlace returns the place of s if it is a value of data node d in memory: an object of d, or a list of
// d's elements and fixed length.
func (m *machine) inPlace(s slot, d uint32) (laze.View, bool) {
	n := &m.r.nodes[d]
	at := uint32(s.b)
	switch {
	case s.kind() == kindObject && s.a() == d:
	case s.kind() == kindListMem && n.kind == layout.NodeKindList && n.length > 0 && n.length == s.a() && uint32(s.b>>32) == n.elem:
		at = m.start(s)
	default:
		return laze.View{}, false
	}
	return laze.View{Arena: m.arenas[s.mem()], Offset: at}, true
}

// scalarBits returns the bits of s as a scalar of data node d, or the code and message of why it
// is not one.
func (m *machine) scalarBits(s slot, d uint32) (bits uint64, code, msg string) {
	n := &m.r.nodes[d]
	switch n.kind {
	case layout.NodeKindS8, layout.NodeKindS16, layout.NodeKindS32:
		if v, spare := int64(s.b), 64-8*n.size; v<<spare>>spare != v {
			return 0, "argument_range", strconv.FormatInt(v, 10) + " is not a " + n.kind.String()
		}
	case layout.NodeKindU8, layout.NodeKindU16, layout.NodeKindU32:
		if s.b>>(8*n.size) != 0 {
			return 0, "argument_range", strconv.FormatUint(s.b, 10) + " is not a " + n.kind.String()
		}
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
		for i, name := range n.names {
			if string(m.text(name, &nb)) == string(t) {
				return uint64(i), "", ""
			}
		}
		return 0, "argument_range", htmlescape.Quote(excerpt(t)) + " is not a " + n.kind.String()
	case layout.NodeKindFlags:
		return le(m.mems[s.mem()], uint32(s.b), n.size), "", ""
	}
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

// result returns the slot of the result of a call that bits hold, a value of p. A value in memory is then one of the
// built values. Anything else gives back what the call added to the arena from start on, but the text of a
// string, which moves down.
func (m *machine) result(p param, start uint32, bits uint64) (slot, bool) {
	x := laze.Arg{Arena: m.arenas[self], Bits: bits}
	if p.pass == laze.PassBits {
		m.a.Truncate(start)
	}
	s, somes, ok := m.passed(self, p, x)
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
		return s, true
	}
	m.a.Truncate(start)
	if s.kind() == kindStr && s.b>>32 == self {
		// The text is all that stays of what the call added.
		n := copy(m.buf[start:], m.buf[uint32(s.b):][:s.a()])
		s.b = self<<32 | uint64(start)
		m.a.SetLen(start + uint32(n))
	}
	return s, true
}

// passed returns the value of p that x, valid, holds in memory k, and how many optionals are around it, for which it
// pays nothing.
func (m *machine) passed(k uint8, p param, x laze.Arg) (s slot, somes uint32, ok bool) {
	n := &m.r.nodes[p.node]
	if p.pass == laze.PassPlace {
		d := p.node
		if n.kind == layout.NodeKindBox {
			d = n.elem
		}
		s, somes = m.peek(k, d, x.View().Offset)
		return s, somes, true
	}
	l := x.List()
	switch n.kind {
	case layout.NodeKindFlags:
		// Flags are an object, which is read in memory.
		at, ok := m.a.Alloc(8, 8)
		if !m.fail(ok) {
			return slot{}, 0, false
		}
		binary.LittleEndian.PutUint64(m.mems[k][at:], x.Bits)
		return mk(kindObject, k<<1, 0, p.node, uint64(at)), 0, true
	case layout.NodeKindString, layout.NodeKindTrusted:
		return strSlot(uint64(k), l.Offset(), l.Len()), 0, true
	case layout.NodeKindList:
		return mk(kindListMem, k<<1, 0, l.Len(), uint64(n.elem)<<32|uint64(l.Offset())), 0, true
	case layout.NodeKindMap:
		return mk(kindMapMem, k<<1, 0, l.Len(), uint64(n.elem)<<32|uint64(l.Offset())), 0, true
	case layout.NodeKindEnum:
		return n.names[uint32(x.Bits)], 0, true
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], x.Bits)
	return decode(b[:], 0, n.load, n.loadTy, 0), 0, true
}

// encode writes s to the arena as a value of data node d, and returns its view, or the code and message
// of why it is not one (spec/template.md Calls). If the arena has no room or too few steps, it stops the machine. An
// object in it is copied, with all it points to, and so is a list or map in memory of the elements it needs. It pays
// a step for each item that it visits, for the bytes of each region that it adds, and for each copy.
func (m *machine) encode(s slot, d uint32) (laze.View, string, string) {
	nodes := m.r.nodes
	root, ok := m.alloc(nodes[d].size, nodes[d].align)
	if !ok {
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
			j, isMap := uint32(f.i), nodes[f.t].kind == layout.NodeKindMap
			if j == f.x.a()<<b2u(isMap) {
				m.frames--
				continue
			}
			m.setI(m.frames-1, f.i+1)
			if !m.pay(1) {
				return laze.View{}, "", ""
			}
			nd, noff, has = nodes[f.t].elem, uint32(f.y.lo), true
			ok := true
			switch size := nodes[nd].size; {
			case !isMap:
				next, ok = m.item(f.x, j)
				noff += j * size
			case j%2 == 0:
				next = m.key(f.x, j/2)
			default:
				next, ok = m.value(f.x, j/2)
			}
			if !ok {
				return laze.View{}, "", ""
			}
			if isMap {
				part := nodes[nd].fields[j%2]
				nd, noff = part.node, noff+j/2*nodes[nd].size+part.offset
			}
			continue
		}
		has = false
		v, d, off := next, nd, noff
		n := &nodes[d]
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
			at, ok := m.alloc(uint32(len(t)), 1)
			if !ok {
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
			nd, noff = n.elem, off+n.align
		case k == layout.NodeKindBox:
			at, ok := m.alloc(nodes[n.elem].size, nodes[n.elem].align)
			if !ok {
				return laze.View{}, "", ""
			}
			binary.LittleEndian.PutUint32(m.buf[off:], at)
			next, nd, noff, has = v, n.elem, at, true
		case k == layout.NodeKindList && (v.kind() == kindListMem || v.kind() == kindListBuilt),
			k == layout.NodeKindMap && (v.kind() == kindMapMem || v.kind() == kindMapBuilt):
			en := &nodes[n.elem]
			count := v.a()
			if n.length > 0 && count != n.length {
				return laze.View{}, "argument_range", "a list of " + strconv.FormatUint(uint64(count), 10) + " is not a list of " + strconv.FormatUint(uint64(n.length), 10)
			}
			if (v.kind() == kindListMem || v.kind() == kindMapMem) && uint32(v.b>>32) == n.elem {
				x := m.inMemory(v)
				if n.length > 0 {
					x.Bits = uint64(m.start(v))
				}
				if !m.copyAt(off, d, x) {
					return laze.View{}, "", ""
				}
				break
			}
			at := off
			if n.length == 0 {
				size := uint64(count) * uint64(en.size)
				var ok bool
				if at, ok = m.alloc(uint32(min(size, math.MaxUint32)), en.align); !ok {
					return laze.View{}, "", ""
				}
				if count == 0 {
					at = en.align
				}
				binary.LittleEndian.PutUint32(m.buf[off:], at)
				binary.LittleEndian.PutUint32(m.buf[off+4:], count)
			}
			if !m.pushFrame(frame{kind: frameEncode, x: v, y: slot{lo: uint64(at)}, t: d}) {
				return laze.View{}, "", ""
			}
		case v.kind() == kindObject && v.a() == d:
			if !m.copyAt(off, d, m.r.typeOf(d).At(laze.View{Arena: m.arenas[v.mem()], Offset: uint32(v.b)}).Arg) {
				return laze.View{}, "", ""
			}
		default:
			return laze.View{}, "argument_range", "a value is not of type " + n.kind.String()
		}
	}
}
