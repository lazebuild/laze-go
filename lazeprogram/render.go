package lazeprogram

import (
	"errors"
	"io"
	"math"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/program"
	"laze.build/laze/lazehtml"
	"laze.build/laze/lazejson"
)

// Chunk is the most bytes of one write of a render to its sink of output.
const Chunk = arena.Chunk

// slack is the least room for output that a write needs, for what is written whole.
const slack = 32

// render is where a render writes.
type render struct {
	out     io.Writer   // its sink of output
	reports laze.Values // its sink of reports, or nil if it has none
}

// hold starts to hold the output as the value of a call, and returns where it starts in the piece. The first call
// passes on the output so far, and takes half of the free bytes, for its output and that of the calls in it. So the
// piece is empty when it takes its room, and moves nothing to grow, whatever a template does. It reports false if the
// sink refuses.
func (m *machine) hold() (int, bool) {
	if m.held == 0 {
		if !m.pass() {
			return 0, false
		}
		m.widen(len(m.a.Free()) / 2)
	}
	m.held++
	return len(m.piece), true
}

// release ends what hold returned start for, and returns the output as a string. The last call gives back the room
// that the first took, so the output that follows is passed on in pieces again.
func (m *machine) release(start int) (slot, bool) {
	m.held--
	at, n := m.a.Len(), len(m.piece)-start
	if !m.fail(n <= arena.MaxListBytes && m.free(n)) {
		return slot{}, false
	}
	m.a.SetLen(at + uint32(copy(m.buf[at:], m.piece[start:])))
	m.piece = m.piece[:start]
	m.pack()
	return strSlot(self, at, uint32(n)), true
}

// room returns the room that the piece has as a text, for code that writes while the piece can't move.
func (m *machine) room() *arena.Text {
	t := &m.a.Call().Text
	t.B = m.piece[len(m.piece):]
	return t
}

// wrote returns true if err, the error of a write to a sink of the render, is nil, and else stops the run.
func (m *machine) wrote(err error) bool {
	if err == nil {
		return true
	}
	m.stop, m.err = stopRefused, err
	switch {
	case errors.Is(err, laze.ErrTooLarge):
		m.stop = stopArena
	case errors.Is(err, laze.ErrCostLimit):
		m.stop = stopCost
	}
	return false
}

// pass passes on the output so far, and gives back the room of the piece.
func (m *machine) pass() bool {
	var err error
	if len(m.piece) > 0 {
		m.lend()
		_, err = m.render.out.Write(m.piece)
		m.piece = m.piece[:0]
	}
	m.pack()
	return m.wrote(err)
}

// put writes s through escaper esc to the output, as much at a time as surely fits. A piece of output that is full is
// passed on. The next one takes a small part of what is free then, so the values and the code that the run calls
// have the rest, and the piece need not move for each call.
func (m *machine) put(esc int, s []byte) bool {
	for len(s) > 0 {
		if cap(m.piece)-len(m.piece) < slack {
			if m.held > 0 {
				return m.fail(false)
			}
			if !m.pass() || !m.fail(m.widen(min(Chunk, max(slack, len(m.a.Free())/32)))) {
				return false
			}
		}
		m.piece, s = htmlescape.Append(m.piece, esc, s)
	}
	return true
}

// textOp runs text a. It pays for string constant a, and writes it.
func (m *machine) textOp(a uint32) bool {
	s := m.r.p.consts[a]
	if !m.payBytes(uint64(s.a())) {
		return false
	}
	var buf [4]byte
	return m.put(htmlescape.Verbatim, m.text(s, &buf))
}

// emit runs the emit esc at pc of the func running, where a report is. It writes v through escaper esc
// (laze spec/program.md Templates).
func (m *machine) emit(esc program.Escaper, v slot, pc int) bool {
	if v.isError() {
		m.stop, m.msg = stopRender, m.errorText(v)
		return false
	}
	if esc == program.EscaperJson {
		return m.json(v)
	}
	var digits [20]byte
	var buf [4]byte
	var s []byte
	switch v.tag() {
	case kindStr:
		if !m.payBytes(uint64(v.a())) {
			return false
		}
		s = m.text(v, &buf)
	case kindInt:
		s = strconv.AppendInt(digits[:0], int64(v.b), 10)
	case kindUint:
		s = strconv.AppendUint(digits[:0], v.b, 10)
	default:
		panic("lazeprogram: a hole of a value without text")
	}
	if r := htmlescape.Replacement(int(esc), s); r != "" {
		filter := lazehtml.FilterUrl
		if esc == program.EscaperResourceComponent {
			filter = lazehtml.FilterResourceComponent
		}
		if m.render.reports != nil && !m.report(filter, m.spanAt(m.fn, uint32(pc))) {
			return false
		}
		esc, s = program.EscaperVerbatim, append(digits[:0], r...)
	}
	return m.put(int(esc), s)
}

// report puts a report of filter at source position at to the sink of reports.
func (m *machine) report(filter lazehtml.Filter, at uint32) bool {
	m.lend()
	a, top := m.arenas[self], m.a.Len()
	label, line, col := sourceAt(m.r.p.view, at)
	r, err := lazehtml.NewReport(a)
	if !m.fail(err == nil) {
		return false
	}
	l, err := a.NewBytes(label.Bytes())
	if !m.fail(err == nil) {
		return false
	}
	r.SetLabel(laze.String(l))
	r.SetLine(line)
	r.SetCol(col)
	r.SetFilter(filter)
	err = m.render.reports.Put(r.VIEW.Arg())
	m.a.Truncate(top)
	return m.wrote(err)
}

// putString pays for the string s, and writes it as JSON through the script escapes.
func (m *machine) putString(s slot) bool {
	if !m.payBytes(uint64(s.a())) {
		return false
	}
	var buf [4]byte
	return m.put(htmlescape.Verbatim, []byte(`"`)) && m.put(htmlescape.JSON, m.text(s, &buf)) && m.put(htmlescape.Verbatim, []byte(`"`))
}

// json writes a JSON hole: v, not an error, as compact JSON (laze spec/json.md) through the script
// escapes, a value of the walk at a time. Each value pays a step, then stops with its own error,
// then a string or object pays its bytes and is written. The walk is inside at most maxCompareDepth lists
// and maps.
func (m *machine) json(v slot) bool {
	m.startWalk()
	if !m.pay(1) {
		return false
	}
	next, has := v, true
	for {
		if has {
			has = false
			if !m.jsonValue(next) {
				return false
			}
		}
		last := m.frames - 1
		if last < 0 {
			return true
		}
		f := m.frameAt(last)
		s, i := f.x, uint32(f.i)
		isMap := isMapKind(s.kind())
		if i == s.a() {
			m.frames = last
			end := "]"
			if isMap {
				end = "}"
			}
			if !m.put(htmlescape.Verbatim, []byte(end)) {
				return false
			}
			continue
		}
		m.setI(last, f.i+1)
		if i > 0 && !m.put(htmlescape.Verbatim, []byte(",")) {
			return false
		}
		var ok bool
		if !isMap {
			if !m.pay(1) {
				return false
			}
			if next, ok = m.item(s, i); !ok {
				return false
			}
			has = true
			continue
		}
		k := m.key(s, i)
		if k.kind() == kindStr {
			ok = m.putString(k)
		} else {
			var d [24]byte
			q := append(d[:0], '"')
			switch k.kind() {
			case kindBool:
				q = strconv.AppendBool(q, k.b != 0)
			case kindInt:
				q = strconv.AppendInt(q, int64(k.b), 10)
			default:
				q = strconv.AppendUint(q, k.b, 10)
			}
			ok = m.put(htmlescape.Verbatim, append(q, '"'))
		}
		if !ok || !m.put(htmlescape.Verbatim, []byte(":")) || !m.pay(1) {
			return false
		}
		if next, ok = m.value(s, i); !ok {
			return false
		}
		has = true
	}
}

// jsonValue writes one value of a JSON hole's walk: a scalar or object, or a list or map opened.
func (m *machine) jsonValue(s slot) bool {
	// An optional is its value, or null for none.
	if !s.isError() {
		s = s.withSomes(0)
	}
	var buf [32]byte
	b := buf[:0]
	switch s.tag() {
	case kindOptional:
		b = append(b, "null"...)
	case kindBool:
		b = strconv.AppendBool(b, s.b != 0)
	case kindInt:
		x := int64(s.b)
		mag := uint64(x)
		if x < 0 {
			mag = -mag
		}
		b = jsonnum.AppendInt(b, x < 0, mag)
	case kindUint:
		b = jsonnum.AppendInt(b, false, s.b)
	case kindDouble:
		x := s.double()
		if math.IsNaN(x) || math.IsInf(x, 0) {
			m.stop, m.msg = stopRender, "JSON has no NaN or infinity"
			return false
		}
		b = jsonnum.AppendFloat(b, x, 64)
	case kindStr:
		return m.putString(s)
	case kindListMem, kindListBuilt, kindMapMem, kindMapBuilt:
		isMap := isMapKind(s.kind())
		// The checker gives a JSON hole's value at most maxCompareDepth - 14 levels.
		if !m.pushFrame(frame{kind: frameJSON, x: s}) {
			return false
		}
		if isMap {
			b = append(b, '{')
		} else {
			b = append(b, '[')
		}
	case kindObject:
		return m.jsonObject(s)
	default:
		m.stop, m.msg = stopRender, m.errorText(s)
		return false
	}
	return m.put(htmlescape.Verbatim, b)
}

// jsonObject writes an object of a JSON hole, and nothing of one with an error. So it writes to the room of the piece
// first, which is half of the free bytes, as for a call whose output is held. If the text is too large for that and the
// output streams, the codec runs again to find an error, and then to write. The object pays for one run, once it has
// no error.
func (m *machine) jsonObject(s slot) bool {
	v := m.r.typeOf(s.a()).At(laze.View{Arena: m.arenas[s.mem()], Offset: uint32(s.b)})
	if m.held == 0 {
		// The output so far stays, so that an object with an error is not after part of a page. It is less than a
		// write and 16 KiB, which is all that moves here.
		m.pack()
		m.widen(len(m.a.Free()) / 2)
	}
	start, text := len(m.piece), m.room()
	m.held++
	steps, err := m.marshal(text, v)
	n := start + len(text.B)
	m.held--
	twice := m.held == 0 && errors.Is(err, laze.ErrTooLarge)
	if twice {
		m.pack()
		steps, err = m.marshal(io.Discard, v)
	}
	if je, ok := errors.AsType[*lazejson.Error](err); ok && je.Code != "too_large" {
		m.stop, m.msg = stopRender, "can't write JSON: "+je.Code
		return false
	}
	if !m.wrote(err) || !m.pay(steps) {
		return false
	}
	if twice {
		if !m.pass() {
			return false
		}
		_, err = m.marshal(m.render.out, v)
		return m.wrote(err)
	}
	m.piece = m.piece[:n]
	if n < Chunk {
		m.pack()
		return true
	}
	return m.held > 0 || m.pass()
}

// marshal writes the JSON of v to w, and returns the steps that this takes, which it does not pay.
func (m *machine) marshal(w io.Writer, v laze.Value) (steps uint64, err error) {
	defer m.a.SetSteps(m.a.Steps())
	m.a.SetSteps(math.MaxUint64)
	err = lazejson.MarshalHTML(w, m.arenas[self], v)
	return math.MaxUint64 - m.a.Steps(), err
}

// spanAt returns the position in the set's sources of the instruction at pc of func fn, by binary search of the
// func's spans.
func (m *machine) spanAt(fn, pc uint32) uint32 {
	spans := m.r.p.view.Funcs().At(fn).Spans()
	k := last(spans.Len()/2, func(k uint32) bool { return spans.At(2*k) <= pc })
	return spans.At(2*k + 1)
}

// sourceAt returns where source position at of set p is: its source's label, and its line and
// column from 1.
func sourceAt(p program.Program, at uint32) (laze.String, uint32, uint32) {
	sources := p.Sources()
	s := sources.At(last(sources.Len(), func(k uint32) bool { return sources.At(k).Start() <= at }))
	off := at - s.Start()
	lines := s.Lines()
	line := last(lines.Len(), func(i uint32) bool { return lines.At(i) <= off })
	return s.Label(), line + 1, off - lines.At(line) + 1
}

// last returns the last of 0 to n - 1 for which atMost holds, by binary search. It holds for a
// prefix of them, at least the first.
func last(n uint32, atMost func(uint32) bool) uint32 {
	lo, hi := uint32(0), n
	for lo < hi {
		mid := lo + (hi-lo)/2
		if atMost(mid) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo - 1
}

// errorText returns the text of the error e, as spec/program.md Errors gives it.
func (m *machine) errorText(e slot) string {
	// The detail an error keeps: a key, an index or a name, of the kind its somes holds.
	detail := mk(uint8(e.somes()), 0, 0, e.a(), e.b)
	show := func(s slot) string {
		var buf [4]byte
		switch s.kind() {
		case kindBool:
			return strconv.FormatBool(s.b != 0)
		case kindInt:
			return strconv.FormatInt(int64(s.b), 10)
		case kindUint:
			return strconv.FormatUint(s.b, 10)
		case kindDouble:
			return strconv.FormatFloat(s.double(), 'g', -1, 64)
		case kindStr:
			return string(excerpt(m.text(s, &buf)))
		}
		return "value"
	}
	switch e.code() {
	case program.ErrorDivisionByZero:
		return "division by zero"
	case program.ErrorModulusByZero:
		return "modulus by zero"
	case program.ErrorIntOverflow:
		return "integer overflow"
	case program.ErrorUintOverflow:
		return "unsigned integer overflow"
	case program.ErrorIndexOutOfBounds:
		return "index out of bounds: " + strconv.FormatInt(int64(e.b), 10)
	case program.ErrorNoSuchKey:
		return "no such key: " + show(detail)
	case program.ErrorCaseUnset:
		t := uint32(e.b >> 32)
		var buf [4]byte
		name := func(i uint32) string { return htmlescape.Quote(m.text(m.r.nodes[t].names[i], &buf)) }
		return "case " + name(e.a()) + " isn't set, the value is " + name(uint32(e.b))
	case program.ErrorNoneDereference:
		return "optional.none() dereference"
	case program.ErrorConversion:
		to := "bool"
		switch program.Builtin(e.a()) {
		case program.BuiltinToInt:
			to = "int"
		case program.BuiltinToUint:
			to = "uint"
		case program.BuiltinToDouble:
			to = "double"
		}
		return "type conversion error from 'string' to '" + to + "'"
	case program.ErrorCompareDepth:
		return "values nest too deeply to compare"
	case program.ErrorIndexOutOfRange:
		return "index out of range: " + strconv.FormatInt(int64(e.b), 10)
	case program.ErrorSubstringRange:
		// The end is in 48 bits, two's complement.
		end := int64((uint64(e.somes())<<32|uint64(e.a()))<<16) >> 16
		return "invalid substring range. start: " + strconv.FormatInt(int64(e.b), 10) + ", end: " + strconv.FormatInt(end, 10)
	}
	panic("lazeprogram: no error " + e.code().String())
}
