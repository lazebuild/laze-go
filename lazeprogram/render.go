package lazeprogram

import (
	"cmp"
	"math"
	"slices"
	"strconv"

	"laze.build/laze"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/program"
	"laze.build/laze/lazejson"
)

// Chunk is the most bytes of one write of a render to its sink of output.
const Chunk = 16 << 10

// maxOut is the most room of the output stack that is kept for later writes.
const maxOut = 2 * Chunk

// render is where a render writes, and what it has written.
type render struct {
	sink    laze.Sink
	reports laze.Sink // whose Values are nil for a set of text
	holes   []hole
	// output is the most bytes of output, and depth how deeply define calls may nest.
	output  uint64
	depth   uint32
	written uint64 // the bytes of output so far
	held    uint32 // the define calls open whose output is held, as a value
}

// streamed is the mark of a define call that writes into the output, whose output is not held.
const streamed = math.MaxUint32

// hole is a hole that reports a value its filter replaces: its func and the pc of its emit, and its
// report, a value of lazehtml.TypeReport.
type hole struct {
	at     uint64
	report laze.View
}

// cut writes the pending bytes of the output once there are Chunk of them.
func (m *machine) cut(o *render) bool {
	return m.regs[regOut].used < Chunk || m.flush(o, false)
}

// flush writes the pending bytes of the output in writes of Chunk bytes, and with all the rest too,
// unless a call that is a value is writing. It stops with stopRefused if the sink fails.
func (m *machine) flush(o *render, all bool) bool {
	if o.held > 0 {
		return true
	}
	used := m.regs[regOut].used
	if used < Chunk && (!all || used == 0) {
		return true
	}
	out := m.region(regOut)
	at := 0
	l := m.work.Lend(m.unused(), m.remaining())
	for used-at >= Chunk || all && at < used {
		end := min(at+Chunk, used)
		if _, err := o.sink.Write(out[at:end:end]); err != nil {
			m.stop, m.err = stopRefused, err
			return false
		}
		at = end
	}
	copy(out, out[at:used])
	m.setOut(used - at)
	return m.charge(m.work.Return(l))
}

// setOut sets the bytes of the output stack. It gives back the room that a long write took past maxOut.
func (m *machine) setOut(n int) {
	m.setUsed(regOut, n)
	if g := m.regs[regOut]; g.cap > cells(maxOut) && g.cap > cells(n) {
		caps := m.caps()
		caps[regOut] = max(cells(maxOut), cells(n))
		m.place(caps)
	}
}

// These are what put writes beside the escapers: JSON text through the script escapes, and a
// string as JSON through them.
const (
	writeScript     = htmlescape.JSON + 1
	writeJSONString = htmlescape.JSON + 2
)

// put writes s through w to the output stack, paying for its bytes before they are written. It pays
// against the output limit, or against the bytes counter in a call that is a value, whose output is
// counted where it is written. Its length is measured first unless the most it may write
// fits both what is left and the output stack. It reports whether a filter replaced s.
func (m *machine) put(o *render, w int, s []byte) (filtered, ok bool) {
	left := m.left(o)
	g := m.regs[regOut]
	most := htmlescape.Most(w, len(s))
	if most > left || most > uint64(16*g.cap-g.used) {
		var n uint64
		switch w {
		case writeScript:
			n = htmlescape.ScriptLen(s)
		case writeJSONString:
			n = htmlescape.JSONStringLen(s)
		default:
			n = htmlescape.Len(w, s)
		}
		if most > left && !m.payOut(o, n) {
			return false, false
		}
		// The output is at most the output limit or laze.MaxLimitBytes, so n fits an int.
		if !m.fail(m.room(regOut, int(n), 0)) {
			return false, false
		}
	}
	r := m.region(regOut)
	used := m.regs[regOut].used
	// The room made holds what the escapes write, so they never grow out past it.
	out := r[used:used:len(r)]
	switch w {
	case writeScript:
		out = htmlescape.AppendScript(out, s)
	case writeJSONString:
		out = htmlescape.AppendJSONString(out, s)
	default:
		out, filtered = htmlescape.Append(out, w, s)
	}
	m.setUsed(regOut, used+len(out))
	if most <= left {
		m.payOut(o, uint64(len(out)))
	}
	return filtered, true
}

// left returns the most bytes the output may take: what is left of the output limit, or of the
// bytes in a call that is a value.
func (m *machine) left(o *render) uint64 {
	if o.held > 0 {
		return m.limits.Bytes - m.bytes
	}
	return o.output - o.written
}

// payOut pays for n bytes about to be written, as put does.
func (m *machine) payOut(o *render, n uint64) bool {
	if o.held > 0 {
		return m.alloc(n)
	}
	if o.written+n > o.output {
		m.stop, m.msg, m.err = stopRender, o.larger(), laze.OutputLimit
		return false
	}
	o.written += n
	return true
}

// larger returns the error of output past its limit.
func (o *render) larger() string {
	return "the output is larger than " + strconv.FormatUint(o.output, 10) + " bytes"
}

// textOp runs text a. It writes string constant a, paying a step per 64 of its bytes.
func (m *machine) textOp(o *render, a uint32) bool {
	s := m.r.p.consts[a]
	if !m.payBytes(uint64(s.a())) {
		return false
	}
	var buf [4]byte
	if _, ok := m.put(o, htmlescape.Verbatim, m.text(s, &buf)); !ok {
		return false
	}
	return m.cut(o)
}

// emit runs the emit esc at pc of the func running, where a report is. It writes v through escaper esc
// (laze spec/program.md Templates).
func (m *machine) emit(o *render, esc program.Escaper, v slot, pc int) bool {
	if v.isError() {
		m.stop, m.msg = stopRender, m.errorText(v)
		return false
	}
	if esc == program.EscaperJson {
		return m.json(o, v)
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
	filtered, ok := m.put(o, int(esc), s)
	if !ok {
		return false
	}
	if filtered && o.reports.Values != nil {
		k, _ := slices.BinarySearchFunc(o.holes, uint64(m.fn)<<32|uint64(pc), func(h hole, at uint64) int { return cmp.Compare(h.at, at) })
		l := m.work.Lend(m.unused(), m.remaining())
		if err := o.reports.Put(o.holes[k].report); err != nil {
			m.stop, m.err = stopRefused, err
			return false
		}
		if !m.charge(m.work.Return(l)) {
			return false
		}
	}
	return m.cut(o)
}

// putJSON writes b, JSON text, through the script escapes, and writes the full pieces.
func (m *machine) putJSON(o *render, b []byte) bool {
	if _, ok := m.put(o, writeScript, b); !ok {
		return false
	}
	return m.cut(o)
}

// putJSONString writes the string s as JSON through the script escapes, paying a step per 64 of
// its bytes, and writes the full pieces.
func (m *machine) putJSONString(o *render, s slot) bool {
	if !m.payBytes(uint64(s.a())) {
		return false
	}
	var buf [4]byte
	if _, ok := m.put(o, writeJSONString, m.text(s, &buf)); !ok {
		return false
	}
	return m.cut(o)
}

// json writes a JSON hole: v, not an error, as compact JSON (laze spec/json.md) through the script
// escapes, a value of the walk at a time. Each value pays a step, then stops with its own error,
// then a string or object pays its bytes, then it pays for what it writes and writes it, and the
// full pieces leave, so the output stack holds at most a piece and one write. The walk is inside at
// most maxCompareDepth lists and maps, on regFrames.
func (m *machine) json(o *render, v slot) bool {
	m.truncFrames(0)
	if !m.pay(1) {
		return false
	}
	next, has := v, true
	for {
		if has {
			has = false
			if !m.jsonValue(o, next) {
				return false
			}
		}
		last := m.frames() - 1
		if last < 0 {
			return true
		}
		f := m.frameAt(last)
		s, i := f.x, uint32(f.i)
		isMap := isMapKind(s.kind())
		if i == s.a() {
			m.truncFrames(last)
			end := "]"
			if isMap {
				end = "}"
			}
			if !m.putJSON(o, []byte(end)) {
				return false
			}
			continue
		}
		m.setI(last, f.i+1)
		if i > 0 && !m.putJSON(o, []byte(",")) {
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
			ok = m.putJSONString(o, k)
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
			ok = m.putJSON(o, append(q, '"'))
		}
		if !ok || !m.putJSON(o, []byte(":")) || !m.pay(1) {
			return false
		}
		if next, ok = m.value(s, i); !ok {
			return false
		}
		has = true
	}
}

// jsonValue writes one value of a JSON hole's walk: a scalar or object, or a list or map opened.
func (m *machine) jsonValue(o *render, s slot) bool {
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
		return m.putJSONString(o, s)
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
		return m.jsonObject(o, s)
	default:
		m.stop, m.msg = stopRender, m.errorText(s)
		return false
	}
	return m.putJSON(o, b)
}

// jsonObject writes an object of a JSON hole. The codec runs twice. The first run measures its
// text, storing nothing, and stops with the object's own error. The second, once the object has
// paid its bytes and its text's, writes the text straight to the output stack. Both sort an
// entries list's keys in the free space.
func (m *machine) jsonObject(o *render, s slot) bool {
	ty := m.r.b.typeOf(s.a())
	v := laze.View{Arena: m.arenas[s.mem()], Offset: uint32(s.b)}
	size := m.measure(s).Size
	// An entry is 2 bytes or more, and sorts in 4.
	m.pack(lazejson.EncoderSize + 2*size)
	var enc lazejson.Encoder
	n, sorts, code := enc.Len(m.unused(), ty, v)
	switch code {
	case "":
	case "too_large":
		m.stop = stopArena
		return false
	default:
		m.stop, m.msg = stopRender, "can't write JSON: "+code
		return false
	}
	if !m.payBytes(size) || !m.payOut(o, n) || !m.fail(m.room(regOut, int(n), sorts)) {
		return false
	}
	r := m.region(regOut)
	used := m.regs[regOut].used
	out, code := enc.Append(r[used:used:len(r)], m.unused(), ty, v)
	if code != "" {
		panic("lazeprogram: JSON that was measured fails: " + code)
	}
	m.setUsed(regOut, used+len(out))
	return m.cut(o)
}

// stoppedAt returns the position in set p's sources of the instruction a render stopped at, by
// binary search of its func's spans.
func (m *machine) stoppedAt(p program.Program) uint32 {
	return spanAt(p.Funcs().At(m.at[0]).Spans(), m.at[1])
}

// spanAt returns the source position of the instruction at pc of a func whose spans are spans.
func spanAt(spans program.Uint32List, pc uint32) uint32 {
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
			return string(m.text(s, &buf))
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
		name := func(i uint32) string { return htmlescape.Quote(m.text(m.r.b.name(t, i), &buf)) }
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
