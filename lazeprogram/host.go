package lazeprogram

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strconv"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/valid"
)

// maxParams is the most params of a func that a set exports or calls.
const maxParams = 16

// walk walks s, an argument of a call whose param is of data node d, and pays for passing it (laze
// spec/program.md Host calls): a step for each value in it, and a step per 64 bytes of each string
// and of the span of each object. A list or map in memory of the param's elements pays a step per 64
// bytes of their span, and is not entered. It keeps the optionals, lists and maps it is in on
// regFrames.
func (m *machine) walk(s slot, d uint32) bool {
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
	m.truncFrames(0)
	if !m.pay(1) {
		return false
	}
	b := m.r.b
	if n := &b.nodes[d]; n.kind == layout.NodeKindList && s.tag() == kindListMem || n.kind == layout.NodeKindMap && s.tag() == kindMapMem {
		if uint32(s.b>>32) == b.elem(d) {
			ty := b.typeOf(d)
			_, span := valid.MeasureList(ty.Linked, ty.Index, m.r.mems[s.mem()], m.start(s), s.a(), m.work)
			return m.payBytes(span)
		}
	}
	for {
		ok := true
		switch s.tag() {
		case kindStr:
			ok = m.payBytes(uint64(s.a()))
		case kindObject:
			ty := b.typeOf(s.a())
			_, span := valid.Measure(ty.Linked, ty.Index, m.r.mems[s.mem()], uint32(s.b), m.work)
			ok = m.payBytes(span)
		default:
			// The checker gives an argument at most maxCompareDepth levels.
			ok = width(s) == 0 || m.pushFrame(frame{kind: frameWalk, x: s})
		}
		if !ok {
			return false
		}
		last := m.frames() - 1
		for last >= 0 && m.frameAt(last).i == width(m.frameAt(last).x) {
			last--
		}
		m.truncFrames(last + 1)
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
// them, the kind each of those params passes as, how many params it has with its sinks, and its name as an
// error gives it, such as "site.price". The result is noNode for a func that renders.
type callee struct {
	impl   laze.Implementation
	member uint32
	params []uint32
	kinds  []laze.ArgKind
	total  uint32
	result uint32
	name   string
}

// errRefused is the error of a write past what a call may write. The render that made the call stops
// for the reason its sink holds, whatever error the call fails with.
var errRefused = errors.New("lazeprogram: the render takes no more output")

// through is the render's sink of output as a func that it calls in a hole writes to it, within the
// bytes of output left.
type through struct {
	sink io.Writer
	left uint64
	over bool
	err  error
}

func (t *through) Write(b []byte) (int, error) {
	if uint64(len(b)) > t.left {
		t.over = true
		return 0, errRefused
	}
	done := 0
	for done < len(b) {
		n, err := t.sink.Write(b[done:min(done+Chunk, len(b))])
		done += n
		if err != nil {
			t.err = err
			return done, err
		}
		t.left -= uint64(n)
	}
	return done, nil
}

// collect gathers what a func that renders writes when its call is a value, in the arena to as text,
// within the bytes left.
type collect struct {
	to   *arena.Arena
	left uint64
	stop uint8 // why it takes no more, or stopNone
}

func (c *collect) Write(b []byte) (int, error) {
	if uint64(len(b)) > c.left {
		c.stop = stopMemory
		return 0, errRefused
	}
	n := uint32(len(b))
	at, ok := c.to.Reserve(n, 1)
	if !ok {
		c.stop = stopArena
		return 0, errRefused
	}
	copy(c.to.Buf()[at:], b)
	c.to.SetLen(at + n)
	c.left -= uint64(n)
	return len(b), nil
}

// passed is the render's sink of reports as a func that it calls puts its reports to it.
type passed struct {
	values laze.Values
	err    error
}

func (p *passed) Put(v laze.View) error {
	if p.values == nil {
		return nil
	}
	err := p.values.Put(v)
	if err != nil {
		p.err = err
	}
	return err
}

// callFail stops the run at host call h from source position pos, with code and message.
func (m *machine) callFail(code, message string) bool {
	m.stop, m.code, m.msg = stopCall, code, message
	return false
}

// callHost makes the host call the run paused at, from ctx, with what st holds for calls, and returns
// its result. Each argument is walked, and pays for its values. What the implementation spends in the
// work it gets comes out of what is left. A result in memory moves to the last memory of the run, kept, whose bytes
// only grow, and is read there in place. A func that renders writes into the output if the call
// streams, and its result is then an empty string. Else its output is the result.
func (m *machine) callHost(ctx context.Context, st *state, callees []callee, kept uint8) (slot, bool) {
	q := &m.paused
	m.host, m.pos = q.host, q.offset
	c, o := &callees[q.host], &st.out
	renders := c.result == noNode
	stream := q.stream && o.held == 0 && renders
	if stream && !m.flush(o, true) {
		return slot{}, false
	}
	// What memory, the results kept, the arguments written, the result and the callee's work hold is
	// within the work's max together. The last two each get half of what the others leave, or the work
	// all of it if the call streams, as nothing then holds the result.
	out, written, keep, collected := &st.calls[0], &st.calls[1], &st.calls[2], &st.calls[3]
	out.Reset()
	written.Reset()
	collected.Reset()
	m.trim(st.calls[1:])
	wa := (*arena.Arena)(written)
	wa.SetMax(m.rest(keep.Len()))
	// They are let go also if host code panics.
	defer clear(st.args[:c.total])
	for i := range q.args {
		if !m.walk(m.get(q.sp+i), m.r.b.data[c.params[i]]) {
			return slot{}, false
		}
	}
	for i := range q.args {
		if !m.arg(st, c, i, m.get(q.sp+i)) {
			return slot{}, false
		}
	}
	left := wa.FreeMax()
	if !stream {
		left /= 2
		(*arena.Arena)(out).SetMax(left)
		(*arena.Arena)(collected).SetMax(left)
	}
	var to laze.View
	if !renders {
		var err error
		r := &m.r.b.nodes[m.r.b.data[c.result]]
		if to, err = out.New(r.size, r.align); err != nil {
			m.stop = stopArena
			return slot{}, false
		}
	}
	st.work.Max, st.work.Limits, st.work.Spent = uint32(max(left, 1)), &st.limits, laze.Spent{}
	// The sink sets the limit of the output.
	st.limits = laze.Limits{Steps: m.limits.Steps - m.steps, Bytes: m.limits.Bytes - m.bytes, Output: math.MaxUint32, Depth: 64}
	n := q.args
	st.through = through{sink: o.sink, left: o.output - o.written}
	st.collect = collect{to: (*arena.Arena)(collected), left: st.limits.Bytes}
	st.passed = passed{values: o.reports}
	if renders {
		st.args[n] = laze.Arg{Kind: laze.ArgSink, Sink: &st.collect}
		if stream {
			st.args[n].Sink = &st.through
		}
		n++
		if c.total > uint32(n) {
			st.args[n] = laze.Arg{Kind: laze.ArgValues, Values: &st.passed}
			n++
		}
	}
	err := c.impl.Call(ctx, &st.work, c.member, st.args[:n], to)
	o.written = o.output - st.through.left
	// What the implementation spent, also if it failed or went past what was left.
	m.steps += st.work.Spent.Steps
	m.bytes += st.work.Spent.Bytes
	st.work.Spent = laze.Spent{}
	switch {
	case m.steps > m.limits.Steps:
		m.stop = stopCost
		return slot{}, false
	case m.bytes > m.limits.Bytes:
		m.stop = stopMemory
		return slot{}, false
	case st.through.over:
		m.stop, m.msg = stopAt, o.larger()
		return slot{}, false
	case st.collect.stop != stopNone:
		m.stop = st.collect.stop
		return slot{}, false
	case st.through.err != nil || st.passed.err != nil:
		m.stop, m.err = stopRefused, cmp.Or(st.through.err, st.passed.err)
		return slot{}, false
	case err != nil:
		return slot{}, m.callError(err)
	}
	var r slot
	var ok bool
	switch {
	case stream:
		r, ok = strSlot(spaceText, 0, 0), true
	case renders:
		var text []byte
		if collected.Len() > 0 {
			text = collected.Bytes()[laze.Reserved:]
		}
		if !utf8.Valid(text) {
			return slot{}, m.callFail("call_failed", "it wrote text that is not UTF-8")
		}
		r, ok = m.giveText(text)
	default:
		r, ok = m.result(st, c, to, kept)
	}
	// The render goes on without what the call held.
	return r, ok && m.fail(m.share(int(keep.Len())))
}

// callError stops the run for err, the error of a host call, and returns false.
func (m *machine) callError(err error) bool {
	m.err = err
	var ce *laze.CallError
	var limit laze.Limit
	switch {
	case errors.Is(err, laze.ErrTooLarge):
		m.stop = stopArena
		return false
	case errors.As(err, &limit):
		m.stop = stopCost
		if limit == laze.MemoryLimit {
			m.stop = stopMemory
		}
		return false
	case !errors.As(err, &ce):
		return m.callFail("call_failed", err.Error())
	}
	switch ce.Code {
	case "cost_limit":
		m.stop = stopCost
	case "memory_limit":
		m.stop = stopMemory
	case "too_large":
		m.stop = stopArena
	case "busy":
		m.callFail(ce.Code, "the implementation is in another call")
	case "refused":
		m.callFail(ce.Code, "a sink or a source refused")
	default:
		m.callFail(ce.Code, ce.Message)
	}
	return false
}

// arg sets argument i of a call of c from s, a value of its param's type (spec/template.md Calls).
// A string or bytes in memory, or an object or a list or map in memory of the param's layout,
// passes in place. Another value is written to the arena of written arguments.
func (m *machine) arg(st *state, c *callee, i int, s slot) bool {
	b := m.r.b
	g := c.params[i]
	d := b.data[g]
	a := &st.args[i]
	*a = laze.Arg{Kind: c.kinds[i]}
	switch a.Kind {
	case laze.ArgScalar:
		bits, code, msg := m.scalarBits(s, d)
		if code != "" {
			return m.callFail(code, "argument "+strconv.Itoa(i+1)+": "+msg)
		}
		a.Bits = bits
	case laze.ArgText:
		a.Bytes = m.text(s, &st.inline[i])
	case laze.ArgBytes:
		e := b.elem(d)
		if s.kind() == kindListMem && uint32(s.b>>32) == e {
			start := m.start(s)
			a.Bytes = m.r.mems[s.mem()][start : start+s.a()]
			break
		}
		w := (*arena.Arena)(&st.calls[1])
		at, ok := w.Alloc(s.a(), 1)
		if !ok {
			m.stop = stopArena
			return false
		}
		for j := range s.a() {
			x, _ := m.look(s, j)
			bits, code, msg := m.scalarBits(x, e)
			if code != "" {
				return m.callFail(code, "argument "+strconv.Itoa(i+1)+": "+msg)
			}
			w.Bytes()[at+j] = uint8(bits)
		}
		a.Bytes = w.Bytes()[at : at+s.a()]
	default:
		if a.Kind == laze.ArgList && (s.kind() == kindListMem || s.kind() == kindMapMem) && uint32(s.b>>32) == b.elem(d) {
			a.List = laze.View{Arena: m.r.arenas[s.mem()], Offset: m.start(s)}.Elements(s.a())
			break
		}
		if a.Kind == laze.ArgBox {
			d = b.elem(d)
		}
		if v, ok := m.inPlace(s, d); ok {
			a.Value = v
			break
		}
		off, code, msg := m.encode(s, d, (*arena.Arena)(&st.calls[1]))
		if m.stop != stopNone {
			return false
		}
		if code != "" {
			return m.callFail(code, "argument "+strconv.Itoa(i+1)+": "+msg)
		}
		a.Value = laze.View{Arena: &st.calls[1], Offset: off}
		if a.Kind == laze.ArgList {
			a.List = a.Value.List(0)
		}
	}
	return true
}

// inPlace returns the value s is in memory, if it is a value of data node d there: an object of
// d's layout, or a list or map in memory of d's elements, with a header unless d has a length.
func (m *machine) inPlace(s slot, d uint32) (laze.View, bool) {
	b := m.r.b
	n := &b.nodes[d]
	switch s.kind() {
	case kindObject:
		if !b.sameLayout(s.a(), d) {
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
	// An argument that is bytes has no arena.
	a := m.r.arenas[s.mem()]
	return laze.View{Arena: a, Offset: uint32(s.b)}, a != nil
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
			return 0, "argument_range", htmlescape.Quote(t) + " is not a " + n.kind.String()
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
		return 0, "argument_range", htmlescape.Quote(t) + " is not a " + n.kind.String()
	case layout.NodeKindFlags:
		return le(m.r.mems[s.mem()], uint32(s.b), n.size), "", ""
	}
	// An s64, u64 or f64, whose bits are the slot's.
	return s.b, "", ""
}

// result returns the slot of the result of a call of c, the value at of the first arena of calls, which
// is validated first. A value in memory moves to the memory kept, and is given in place there. A
// scalar's or text's value is given as itself, a string copied in (laze spec/template.md Calls).
func (m *machine) result(st *state, c *callee, at laze.View, kept uint8) (slot, bool) {
	b := m.r.b
	d := b.data[c.result]
	n := &b.nodes[d]
	out, keep := &st.calls[0], &st.calls[2]
	ty := b.typeOf(c.result)
	// Flags are an object, which is read in memory.
	if n.kind <= layout.NodeKindChar || n.kind == layout.NodeKindEnum {
		s, ok := scalarSlot(b, d, ty.Bits(at))
		if !ok {
			return slot{}, m.callFail("call_failed", "its result is not a value of its type")
		}
		return s, m.given(0)
	}
	mem := out.Bytes()
	text := n.kind == layout.NodeKindString || n.kind == layout.NodeKindTrusted
	// A result in memory is held with the results kept until it moves there.
	if !text && !m.fail(m.share(int(keep.Len())+len(mem))) {
		return slot{}, false
	}
	size, span, err := valid.In(ty.Linked, ty.Index, mem, at.Offset, m.work, &m.memory)
	switch {
	case errors.Is(err, valid.ErrArena):
		m.stop = stopArena
		return slot{}, false
	case err != nil:
		return slot{}, m.callFail("call_failed", "its result is not valid: "+err.Error())
	}
	if text {
		ptr, k := u32At(mem, at.Offset), u32At(mem, at.Offset+4)
		return m.giveText(mem[ptr : ptr+k])
	}
	// The result moves to the end of the memory kept, as a copy of its bytes.
	(*arena.Arena)(keep).SetMax(m.rest(out.Len()))
	v, err := laze.Copy(keep, laze.Value{Type: ty, View: at})
	if err != nil || !m.share(int(keep.Len())) {
		m.stop = stopArena
		return slot{}, false
	}
	m.r.arenas[kept], m.r.mems[kept] = keep, keep.Bytes()
	s, somes, around := m.peek(kept, c.result, v.View.Offset)
	switch s.kind() {
	case kindStr:
		if !m.givenSomes(somes) {
			return slot{}, false
		}
		var buf [4]byte
		s, ok := m.giveText(m.text(s, &buf))
		return s.withSomes(uint16(somes)), ok
	case kindListMem, kindMapMem, kindObject:
		if !m.given(somes) || !m.payBytes(span) || !m.alloc(size-uint64(around)) {
			return slot{}, false
		}
		return s.withSomes(uint16(somes)), true
	}
	return s.withSomes(uint16(somes)), m.given(somes)
}

// given pays for a value that a call gives in somes optionals: a step and 8 bytes for it and for each of
// them. More than a slot counts stop with cost_limit.
func (m *machine) given(somes uint32) bool {
	return m.givenSomes(somes) && m.pay(1) && m.alloc(8)
}

func (m *machine) givenSomes(somes uint32) bool {
	for range somes {
		if !m.pay(1) || !m.alloc(8) {
			return false
		}
	}
	if somes > math.MaxUint16 {
		m.stop = stopCost
		return false
	}
	return true
}

// giveText gives the text t, copied into the run's memory. It pays for a value, a step per 64 bytes of t
// and its bytes.
func (m *machine) giveText(t []byte) (slot, bool) {
	n := len(t)
	if !m.given(0) || !m.payBytes(uint64(n)) || !m.alloc(uint64(n)) || !m.fail(m.free(n)) {
		return slot{}, false
	}
	copy(m.buf[m.top:], t)
	return m.commitString(n), true
}

// encode writes s to w as a value of data node d, and returns its offset, or the code and message
// of why it is not one (spec/template.md Calls). If w has no room, it stops the machine with
// stopArena. An object in it is copied, with all it points to.
// The walk keeps the lists and maps it is in on a stack as deep as a value nests.
func (m *machine) encode(s slot, d uint32, w *arena.Arena) (uint32, string, string) {
	b := m.r.b
	root, ok := w.Alloc(b.nodes[d].size, b.nodes[d].align)
	if !ok {
		m.stop = stopArena
		return 0, "", ""
	}
	// open is each list or map the walk is in: the value, its data node, where its items are, and
	// its next item.
	type list struct {
		s       slot
		d, at   uint32
		next, n uint32
	}
	var open [64]list
	depth := 0
	next, nd, noff, has := s, d, root, true
	for {
		if !has {
			if depth == 0 {
				return root, "", ""
			}
			l := &open[depth-1]
			if l.next == l.n {
				depth--
				continue
			}
			j := l.next
			l.next++
			e := b.elem(l.d)
			size := b.nodes[e].size
			next, _ = m.look(l.s, j)
			if b.nodes[l.d].kind == layout.NodeKindMap {
				f, off := b.field(e, j%2)
				nd, noff = f, l.at+(j/2)*size+off
			} else {
				nd, noff = e, l.at+j*size
			}
			has = true
			continue
		}
		has = false
		v, d, off := next, nd, noff
		n := &b.nodes[d]
		mem := w.Bytes()
		switch k := n.kind; {
		case k <= layout.NodeKindChar || k == layout.NodeKindEnum:
			bits, code, msg := m.scalarBits(v, d)
			if code != "" {
				return 0, code, msg
			}
			for i := range n.size {
				mem[off+i] = uint8(bits >> (8 * i))
			}
		case k == layout.NodeKindString || k == layout.NodeKindTrusted:
			var buf [4]byte
			t := m.text(v, &buf)
			at, ok := w.Alloc(uint32(len(t)), 1)
			if !ok {
				m.stop = stopArena
				return 0, "", ""
			}
			if len(t) == 0 {
				at = 1
			}
			mem = w.Bytes()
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
			if !ok {
				m.stop = stopArena
				return 0, "", ""
			}
			binary.LittleEndian.PutUint32(w.Bytes()[off:], at)
			next, nd, noff, has = v, e, at, true
		case k == layout.NodeKindList && (v.kind() == kindListMem || v.kind() == kindListBuilt),
			k == layout.NodeKindMap && (v.kind() == kindMapMem || v.kind() == kindMapBuilt):
			e := b.elem(d)
			en := &b.nodes[e]
			count := v.a()
			if n.length > 0 && count != n.length {
				return 0, "argument_range", "a list of " + strconv.FormatUint(uint64(count), 10) + " is not a list of " + strconv.FormatUint(uint64(n.length), 10)
			}
			at := off
			if n.length == 0 {
				var ok bool
				if at, ok = w.Alloc(count*en.size, en.align); !ok {
					m.stop = stopArena
					return 0, "", ""
				}
				if count == 0 {
					at = en.align
				}
				binary.LittleEndian.PutUint32(w.Bytes()[off:], at)
				binary.LittleEndian.PutUint32(w.Bytes()[off+4:], count)
			}
			if (v.kind() == kindListMem || v.kind() == kindMapMem) && uint32(v.b>>32) == e {
				// Elements of one layout copy as they are, with what they point to.
				start := m.start(v)
				if en.kind == layout.NodeKindU8 {
					// An argument that is bytes has no arena.
					copy(w.Bytes()[at:], m.r.mems[v.mem()][start:start+count])
					break
				}
				for j := range count {
					src := laze.Value{Type: b.typeOf(e), View: laze.View{Arena: m.r.arenas[v.mem()], Offset: start + j*en.size}}
					if laze.CopyAt(laze.View{Arena: (*laze.Arena)(w), Offset: at + j*en.size}, src) != nil {
						m.stop = stopArena
						return 0, "", ""
					}
				}
				break
			}
			if count == 0 {
				break
			}
			if depth == len(open) {
				return 0, "argument_range", "a value nests too deep"
			}
			width := count
			if k == layout.NodeKindMap {
				width = 2 * count
			}
			open[depth] = list{v, d, at, 0, width}
			depth++
		case v.kind() == kindObject && b.sameLayout(v.a(), d):
			src := laze.Value{Type: b.typeOf(v.a()), View: laze.View{Arena: m.r.arenas[v.mem()], Offset: uint32(v.b)}}
			if laze.CopyAt(laze.View{Arena: (*laze.Arena)(w), Offset: off}, src) != nil {
				m.stop = stopArena
				return 0, "", ""
			}
		default:
			return 0, "argument_range", "a value is not of type " + n.kind.String()
		}
	}
}
