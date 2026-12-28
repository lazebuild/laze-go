package lazeprogram

import (
	"cmp"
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
			a := m.arenas[s.mem()]
			if a == nil {
				// An argument that is bytes has no arena.
				return m.payBytes(uint64(s.a()))
			}
			list := laze.View{Arena: a, Offset: m.start(s)}.Elements(s.a())
			return m.payBytes(b.typeOf(d).MeasureArg(m.work, laze.Arg{Kind: laze.ArgList, List: list}).Span)
		}
	}
	for {
		ok := true
		switch s.tag() {
		case kindStr:
			ok = m.payBytes(uint64(s.a()))
		case kindObject:
			ok = m.payBytes(m.measure(s).Span)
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

// measure returns the extent of the object s.
func (m *machine) measure(s slot) laze.Extent {
	v := laze.View{Arena: m.arenas[s.mem()], Offset: uint32(s.b)}
	return m.r.b.typeOf(s.a()).MeasureArg(m.work, laze.Arg{Kind: laze.ArgValue, Value: v})
}

// callArenas are the arenas of the host call that a render makes, over the free space: the arguments that
// it writes, then the result.
type callArenas struct{ written, result *laze.Arena }

// arenaOver returns an empty arena over b, which is shorter than 4 GiB, that does not grow.
func arenaOver(b []byte) laze.Arena { return laze.Arena(arena.Over(b)) }

// noReports takes the reports of a call that a render without a sink of reports makes.
var noReports = laze.ValuesFunc(func(laze.View) error { return nil })

// callFail stops the run at host call h from source position pos, with code and message.
func (m *machine) callFail(code, message string) bool {
	m.stop, m.code, m.msg = stopCall, code, message
	return false
}

// callHost makes the host call the run paused at, from ctx, and returns its result. args is room for its
// arguments. Each is walked, and pays for its values. What the implementation spends comes out of what is
// left. A result in memory moves to the memory kept, and is read there in place. A func that renders writes
// into the output if the call streams, and its result is then an empty string. Else its output is the
// result.
func (m *machine) callHost(ctx context.Context, args []laze.Arg, callees []callee, in callArenas) (slot, bool) {
	q := &m.paused
	m.host, m.pos = q.host, q.offset
	c, o := &callees[q.host], &m.render
	renders := c.result == noNode
	stream := q.stream && o.held == 0 && renders
	if stream && !m.flush(o, true) {
		return slot{}, false
	}
	for i := range q.args {
		if !m.walk(m.get(q.sp+i), m.r.b.data[c.params[i]]) {
			return slot{}, false
		}
	}
	// The free space holds the arguments written, then the result in half of what is left, or its text.
	// The callee works in the rest.
	m.lend(0)
	work := m.work
	*in.written = arenaOver(work.Memory)
	for i := range q.args {
		if !m.arg(&args[i], c, i, m.get(q.sp+i), in.written) {
			return slot{}, false
		}
	}
	(*arena.Arena)(in.written).Seal()
	free := work.Memory[in.written.Len():]
	var to laze.View
	half := len(free) / 2
	switch {
	case stream:
	case renders:
		*in.result, free = arenaOver(free[:half]), free[half:]
	default:
		r := &m.r.b.nodes[m.r.b.data[c.result]]
		if isScalar(r.kind) {
			half = min(half, 2*laze.Reserved)
		}
		*in.result, free = arenaOver(free[:half]), free[half:]
		var err error
		if to, err = in.result.New(r.size, r.align); err != nil {
			m.stop = stopArena
			return slot{}, false
		}
	}
	out, reports := laze.Sink{Writer: in.result, Left: m.limits.Bytes - m.bytes}, o.reports
	own := true // whether out.Left is what this render has left
	if stream {
		out = o.sink
		if left := o.output - o.written; left <= out.Left {
			out.Left = left
		} else {
			own = false
		}
	}
	if reports.Values == nil {
		reports.Values = noReports
	}
	given, n := out.Left, q.args
	if renders {
		args[n] = laze.Arg{Kind: laze.ArgSink, Sink: out}
		if args[n+1] = (laze.Arg{Kind: laze.ArgValues, Sink: reports}); c.total > uint32(n)+1 {
			n++
		}
		n++
	}
	limits, spent := work.Limits, work.Spent
	work.Memory = free
	// The sink holds the limit of the output.
	work.Limits = laze.Limits{Steps: m.limits.Steps - m.steps, Bytes: m.limits.Bytes - m.bytes, Output: math.MaxUint32, Depth: 64}
	err := laze.Call(ctx, c.impl, work, c.member, args[:n], to)
	// What the implementation spent counts, also if it failed or went past what was left.
	m.steps += work.Spent.Steps - spent.Steps
	m.bytes += work.Spent.Bytes - spent.Bytes
	work.Limits, work.Spent = limits, spent
	if renders {
		out, reports.Err = args[q.args].Sink, args[q.args+1].Sink.Err
	}
	if stream {
		o.sink.Left -= given - out.Left
		o.written += given - out.Left
	}
	switch {
	case m.steps > m.limits.Steps:
		m.stop = stopCost
		return slot{}, false
	case m.bytes > m.limits.Bytes:
		m.stop = stopMemory
		return slot{}, false
	case stream && own && out.Err == laze.OutputLimit:
		m.stop, m.msg, m.err = stopAt, o.larger(), laze.OutputLimit
		return slot{}, false
	case !stream && out.Err == laze.OutputLimit:
		m.stop = stopMemory
		return slot{}, false
	case !stream && out.Err != nil:
		m.stop = stopArena
		return slot{}, false
	case out.Err != nil || reports.Err != nil:
		m.stop, m.err = stopRefused, cmp.Or(out.Err, reports.Err)
		return slot{}, false
	case err != nil:
		return slot{}, m.callError(err)
	case stream:
		return strSlot(spaceText, 0, 0), true
	case renders:
		var text []byte
		if in.result.Len() > 0 {
			text = in.result.Bytes()[laze.Reserved:]
		}
		if !utf8.Valid(text) {
			return slot{}, m.callFail("call_failed", "it wrote text that is not UTF-8")
		}
		return m.giveText(text)
	}
	return m.result(c, in, to)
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

// arg sets a, argument i of a call of c, from s, a value of its param's type (spec/template.md Calls).
// A string or bytes in memory, or an object or a list or map in memory of the param's layout,
// passes in place. Another value is written to written.
func (m *machine) arg(a *laze.Arg, c *callee, i int, s slot, written *laze.Arena) bool {
	b := m.r.b
	g := c.params[i]
	d := b.data[g]
	*a = laze.Arg{Kind: c.kinds[i]}
	switch a.Kind {
	case laze.ArgScalar:
		bits, code, msg := m.scalarBits(s, d)
		if code != "" {
			return m.callFail(code, "argument "+strconv.Itoa(i+1)+": "+msg)
		}
		a.Bits = bits
	case laze.ArgText:
		// A string that its slot holds is written, so that its bytes are in the work.
		var inline *[4]byte
		if s.b>>32 == spaceInline {
			at, ok := (*arena.Arena)(written).Alloc(4, 1)
			if !m.fail(ok) {
				return false
			}
			inline = (*[4]byte)(written.Bytes()[at:])
		}
		a.Bytes = m.text(s, inline)
	case laze.ArgBytes:
		e := b.elem(d)
		if s.kind() == kindListMem && uint32(s.b>>32) == e {
			start := m.start(s)
			a.Bytes = m.mems[s.mem()][start : start+s.a()]
			break
		}
		w := (*arena.Arena)(written)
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
			a.List = laze.View{Arena: m.arenas[s.mem()], Offset: m.start(s)}.Elements(s.a())
			break
		}
		if a.Kind == laze.ArgBox {
			d = b.elem(d)
		}
		if v, ok := m.inPlace(s, d); ok {
			a.Value = v
			break
		}
		off, code, msg := m.encode(s, d, (*arena.Arena)(written))
		if m.stop != stopNone {
			return false
		}
		if code != "" {
			return m.callFail(code, "argument "+strconv.Itoa(i+1)+": "+msg)
		}
		a.Value = laze.View{Arena: written, Offset: off}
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
	a := m.arenas[s.mem()]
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
		return le(m.mems[s.mem()], uint32(s.b), n.size), "", ""
	}
	// An s64, u64 or f64, whose bits are the slot's.
	return s.b, "", ""
}

// isScalar reports whether a value of kind k is its bits, with no memory of its own.
func isScalar(k layout.NodeKind) bool { return k <= layout.NodeKindChar || k == layout.NodeKindEnum }

// result returns the slot of the result of a call of c, the value at of in.result, which is validated
// first. A value in memory moves to the memory kept, and is given in place there. A scalar's or text's
// value is given as itself, a string copied in (laze spec/template.md Calls).
func (m *machine) result(c *callee, in callArenas, at laze.View) (slot, bool) {
	b := m.r.b
	d := b.data[c.result]
	n := &b.nodes[d]
	ty := b.typeOf(c.result)
	// Flags are an object, which is read in memory.
	if isScalar(n.kind) {
		s, ok := scalarSlot(b, d, ty.Bits(at))
		if !ok {
			return slot{}, m.callFail("call_failed", "its result is not a value of its type")
		}
		return s, m.given(0)
	}
	// The work's memory is what the callee had, which holds the claims, as it is no less than the result.
	x, err := ty.ValidateArg(m.work, laze.Arg{Kind: laze.ArgValue, Value: at})
	switch {
	case errors.Is(err, laze.ErrTooLarge):
		m.stop = stopArena
		return slot{}, false
	case err != nil:
		return slot{}, m.callFail("call_failed", "its result is not valid: "+err.Error())
	}
	if n.kind == layout.NodeKindString || n.kind == layout.NodeKindTrusted {
		return m.giveText(at.Str(0).Bytes())
	}
	// The result moves to the end of the memory kept, as a copy. The copy is of the same regions, which may
	// need more padding there, and then takes another try with twice the room.
	size, span := x.Size, x.Span
	held := int(in.written.Len() + in.result.Len())
	keep := m.arenas[m.kept]
	var v laze.Value
	for n := int(in.result.Len()) + laze.Reserved; ; n *= 2 {
		if !m.fail(m.room(regKept, n, held)) {
			return slot{}, false
		}
		m.keep()
		if v, err = laze.Copy(keep, laze.Value{Type: ty, View: at}); err == nil {
			break
		}
	}
	m.setUsed(regKept, int(keep.Len()))
	m.mems[m.kept] = keep.Bytes()
	kept := m.kept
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
					copy(w.Bytes()[at:], m.mems[v.mem()][start:start+count])
					break
				}
				for j := range count {
					src := laze.Value{Type: b.typeOf(e), View: laze.View{Arena: m.arenas[v.mem()], Offset: start + j*en.size}}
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
			src := laze.Value{Type: b.typeOf(v.a()), View: laze.View{Arena: m.arenas[v.mem()], Offset: uint32(v.b)}}
			if laze.CopyAt(laze.View{Arena: (*laze.Arena)(w), Offset: off}, src) != nil {
				m.stop = stopArena
				return 0, "", ""
			}
		default:
			return 0, "argument_range", "a value is not of type " + n.kind.String()
		}
	}
}
