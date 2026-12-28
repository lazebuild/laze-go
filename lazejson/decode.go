package lazejson

import (
	"encoding/binary"
	"io"
	"math"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/jsonnum"
	meta "laze.build/laze/internal/schema"
)

// op is what an open frame decodes.
type op uint8

const (
	opList  op = iota
	opTuple    // a tuple or fixed-length list
	opRecord
	opTagged // a tagged variant's payload record, whose tag member is not one of its fields
	opCased
	opMap
	opEntries
	opFlags
)

// space is where a slot is: the arena's values, or its top, where off is a distance from the
// buffer's end, which survives growth.
type space uint8

const (
	spaceArena space = iota
	spaceTop
)

// slot is where a value's inline part is written.
type slot struct {
	space space
	off   uint32
}

// plus returns the slot n bytes on, which is further from the end on the top.
func (s slot) plus(n uint32) slot {
	if s.space == spaceTop {
		return slot{spaceTop, s.off - n}
	}
	return slot{spaceArena, s.off + n}
}

// frame is an open array or object being decoded.
type frame struct {
	op    op
	space space
	floor uint8  // the models' slots in use when it opened
	level uint16 // the container's level (spec layout.md Validation)
	ty    uint32 // the container's node; Record, Tagged: the record's, or none for a case without payload
	off   uint32
	at    uint32 // position of the `[` or `{`
	base  uint32 // topLen() when it opened; Record, Tagged: after its seen bitset, the item at base
	count uint32 // items or members read
	next  uint32 // Record: predicted field. List, Map, fixed list: element size. Cased: 1 once read
	aux   uint32 // List, Map, fixed list: element type. Tagged: the variant. Cased: the case
	dup   uint32 // Record, Tagged: position of the first repeated member's value, or 0
}

func (f *frame) slot() slot { return slot{f.space, f.off} }

func (f *frame) bitsetLen(fields uint32) uint32 {
	if f.op == opTagged {
		fields++
	}
	return (fields + 7) / 8
}

// text is a key or short string: a range of the window, or a top item when it had escapes.
type text struct {
	top   bool
	start uint32 // a position, or the top item's distance
	n     uint32
	pop   uint32 // topLen() before the item was pushed
}

// decoder is one Unmarshal call's state. It holds no staging, which is on the arena's top. Its
// frames are fixed and reused unzeroed, as the encoder's are.
//
// A position is a byte's offset in the whole text. in is the window, the text from position base on,
// as far as it has been read. For a text in memory that is all of it, and src is nil.
type decoder struct {
	t    models
	in   []byte
	base uint32
	pos  uint32
	next byte // what peek returned last
	// look is where the object starts that a tagged variant reads again once it finds its tag, and key
	// where a text starts that the decoder still reads in the window. Each is none if there is none.
	look, key uint32
	// src is what is left of a text that is read, until it ends, and work the memory whose free space
	// holds the window. failed is the fault that reading ended with, if it did, whatever came of the
	// text before it, and err is src's error that it is for.
	src    io.Reader
	work   *arena.Work
	failed fault
	err    error
	a      *arena.Arena
	fr     frame
	frames [maxDepth]frame // the open frame's parents
	depth  uint32          // the open frames
	level  uint32          // the level of the value holding the one begin decodes next
}

// decode decodes in as a value of t into a, returning the offset of its inline part. Staging uses
// the arena's top above what is there on entry, as on return. On failure a's values are as they
// were.
func (d *decoder) decode(t laze.Type, in []byte, a *laze.Arena) (uint32, fault) {
	ar := (*arena.Arena)(a)
	if uint64(len(in)) > maxBytes {
		return 0, fault{codeTooLarge, 0}
	}
	lo, top := ar.Len(), ar.TopLen()
	d.in, d.base, d.pos, d.look, d.key = in, 0, 0, none, none
	d.a, d.fr, d.depth, d.level = ar, frame{}, 0, 0
	d.t.reset(t.Linked)
	off, e := d.run(d.t.chase(t.Index), top)
	if !d.failed.Ok() {
		e = d.failed
	}
	d.in, d.a = nil, nil
	ar.TruncateTop(top)
	if !e.Ok() {
		ar.Rewind(lo)
	}
	return off, e
}

// decodeFrom decodes what r reads as decode does it in memory, through a window in work. It returns
// r's error if that ended it.
func (d *decoder) decodeFrom(t laze.Type, r io.Reader, work *arena.Work, a *laze.Arena) (uint32, fault, error) {
	work.Begin()
	defer work.End()
	if !work.GrowFree(windowSize) {
		return 0, fault{codeTooLarge, 0}, nil
	}
	d.src, d.work = r, work
	off, e := d.decode(t, work.Free()[:0], a)
	err := d.err
	d.src, d.work, d.err, d.failed = nil, nil, nil, fault{}
	return off, e, err
}

func (d *decoder) run(ty, top uint32) (uint32, fault) {
	n := d.node(ty)
	off, ok := d.a.Alloc(n.size(), n.align())
	if !ok {
		return 0, fault{codeTooLarge, 0}
	}
	d.peek()
	if e := d.begin(ty, slot{spaceArena, off}); !e.Ok() {
		return 0, e
	}
	for steps := uint32(0); d.depth > 0; steps++ {
		if steps > d.pos {
			panic("laze: a step read no token")
		}
		d.t.truncate(uint32(d.fr.floor))
		if e := d.step(); !e.Ok() {
			return 0, e
		}
	}
	if d.peek(); len(d.from(d.pos)) > 0 {
		return 0, d.syntax()
	}
	if d.a.TopLen() != top {
		panic("laze: top not as on entry")
	}
	return off, fault{}
}

func (d *decoder) step() fault {
	switch d.fr.op {
	case opList:
		return d.listStep()
	case opTuple:
		return d.tupleStep()
	case opRecord, opTagged:
		return d.recordStep()
	case opMap, opEntries:
		return d.mapStep()
	case opCased:
		return d.casedStep()
	}
	return d.flagsStep()
}

func (d *decoder) node(t uint32) node { return d.t.at(t) }

// push pushes n zero bytes on the top, returning their distance.
func (d *decoder) push(n, at uint32) (uint32, fault) {
	w, ok := d.a.PushTop(n)
	if !ok {
		return 0, fault{codeTooLarge, d.at(at)}
	}
	return w, fault{}
}

// mem returns the bytes from s to the end of its region.
func (d *decoder) mem(s slot) []byte {
	if s.space == spaceTop {
		return d.a.TopAt(s.off)
	}
	return d.a.Buf()[s.off:d.a.Len()]
}

func (d *decoder) put(s slot, x uint64, n uint32) {
	b := d.mem(s)
	switch n {
	case 1:
		b[0] = byte(x)
	case 2:
		binary.LittleEndian.PutUint16(b, uint16(x))
	case 4:
		binary.LittleEndian.PutUint32(b, uint32(x))
	case 8:
		binary.LittleEndian.PutUint64(b, x)
	default:
		panic("laze: bad store size")
	}
}

// testAndSet sets bit i of the bytes at s, returning whether it was set.
func (d *decoder) testAndSet(s slot, i uint32) bool {
	b := &d.mem(s)[i/8]
	m := byte(1) << (i % 8)
	was := *b&m != 0
	*b |= m
	return was
}

func (d *decoder) seen(i uint32) bool { return d.testAndSet(slot{spaceTop, d.fr.base}, i) }

// at returns at, or pos for none. pos is the value being decoded, which every caller has peeked.
func (d *decoder) at(at uint32) uint32 {
	if at == none {
		return d.pos
	}
	return at
}

// unbox follows the boxes from t at s, allocating each payload cell, zeroed.
func (d *decoder) unbox(t uint32, s slot, at uint32) (uint32, slot, fault) {
	for range maxChain {
		n := d.node(t)
		if n.kind() != meta.KindBox {
			return t, s, fault{}
		}
		t = d.t.elem(n)
		e := d.node(t)
		cell, ok := d.a.Alloc(e.size(), e.align())
		if !ok {
			return 0, s, fault{codeTooLarge, d.at(at)}
		}
		d.put(s, uint64(cell), 4)
		s = slot{spaceArena, cell}
	}
	panic("laze: a cycle of boxes")
}

func (d *decoder) bytes(t text) []byte {
	if t.top {
		return d.a.TopAt(t.start)[:t.n]
	}
	return d.from(t.start)[:t.n]
}

func (d *decoder) drop(t text) {
	d.key = none
	if t.top {
		d.a.TruncateTop(t.pop)
	}
}

// arenaStr writes t to the arena, returning a string's inline bits: pointer, then length.
func (d *decoder) arenaStr(t text, at uint32) (uint64, fault) {
	if t.n > arena.MaxListBytes {
		return 0, fault{codeTooLarge, d.at(at)}
	}
	if t.n == 0 {
		return 1, fault{}
	}
	p, ok := d.a.Alloc(t.n, 1)
	if !ok {
		return 0, fault{codeTooLarge, d.at(at)}
	}
	copy(d.a.Buf()[p:p+t.n], d.bytes(t))
	return uint64(p) | uint64(t.n)<<32, fault{}
}

// begin decodes the value at pos, which the caller has peeked, as type t into s, whose bytes are
// zero. It decodes a scalar whole, or a container up to its `[` or `{`, opening its frame. It fails
// depth_limit first if the value, or a payload it reaches, has a height that takes it past level
// maxDepth. Options, boxes and untagged variants read no token, so following them is bounded by
// node counts instead. Imports form no cycle, so a chain longer than its schema's node count has
// met a node again and reads nothing.
func (d *decoder) begin(t uint32, s slot) fault {
	c := d.next
	m, left := t>>slotShift, d.t.count(t)
	for range maxChain {
		if t>>slotShift != m {
			m, left = t>>slotShift, d.t.count(t)
		}
		if left == 0 {
			break
		}
		left--
		n := d.node(t)
		if d.level+n.height() > maxDepth {
			return fault{codeDepthLimit, d.pos}
		}
		var e fault
		switch n.kind() {
		case meta.KindBox:
			t, s, e = d.unbox(t, s, none)
		case meta.KindOption:
			if c == 'n' {
				return d.lit("null")
			}
			d.put(s, 1, 1)
			s, t = s.plus(n.payloadOffset()), d.t.elem(n)
		case meta.KindVariant:
			if !n.untagged() {
				return d.value(t, s, c)
			}
			i, ok := untaggedCase(n, c)
			if !ok {
				return d.syntax()
			}
			if i == none {
				return d.mismatch(d.level)
			}
			d.put(s, uint64(i), n.discSize())
			d.level++
			p := d.t.caseTy(n, i)
			if p == none {
				return d.lit("null")
			}
			t, s = p, s.plus(n.payloadOffset())
		default:
			return d.value(t, s, c)
		}
		if !e.Ok() {
			return e
		}
	}
	return d.mismatch(d.level)
}

// untaggedCase returns the case of n that the value starting c takes, or none. It reports false if
// no value starts c.
func untaggedCase(n node, c byte) (uint32, bool) {
	switch c {
	case 'n':
		return n.class(0), true
	case 't', 'f':
		return n.class(1), true
	case '"':
		return n.class(3), true
	case '[':
		return n.class(4), true
	case '{':
		return n.class(5), true
	}
	return n.class(2), startsNumber(c)
}

func (d *decoder) value(t uint32, s slot, c byte) fault {
	n := d.node(t)
	switch k := n.kind(); {
	case k == meta.KindBool && c == 't':
		e := d.lit("true")
		if e.Ok() {
			d.put(s, 1, 1)
		}
		return e
	case k == meta.KindBool && c == 'f':
		return d.lit("false")
	case k == meta.KindF32 || k == meta.KindF64:
		return d.float(n, s, c)
	case isInt(k):
		return d.int(n, s, c)
	case c == '"' && k == meta.KindChar:
		return d.char(s)
	case c == '"' && k == meta.KindString:
		return d.string(s)
	case c == '"' && k == meta.KindEnum:
		return d.enum(n, s)
	case c == '"' && k == meta.KindVariant && n.shorthand():
		return d.shorthand(n, s)
	case c == '{' && k == meta.KindVariant && n.tag() != nil:
		return d.tagged(t, s)
	case c == '{' && (k == meta.KindVariant || k == meta.KindResult):
		return d.open(opCased, t, s, 0, 0)
	case c == '{' && k == meta.KindRecord:
		return d.openRecord(n, t, s)
	case c == '"' && k == meta.KindList && n.hasBase64():
		return d.base64(n, s)
	case c == '{' && k == meta.KindMap, c == '{' && k == meta.KindList && n.entries():
		o := opMap
		if k == meta.KindList {
			o = opEntries
		}
		return d.open(o, t, s, d.t.elem(n), d.node(d.t.elem(n)).size())
	case c == '[' && k == meta.KindList && !(n.entries() || n.hasBase64()):
		o := opList
		if n.len() != 0 {
			o = opTuple
		}
		return d.open(o, t, s, d.t.elem(n), d.node(d.t.elem(n)).size())
	case c == '[' && k == meta.KindTuple:
		return d.open(opTuple, t, s, 0, 0)
	case c == '[' && k == meta.KindFlags:
		return d.open(opFlags, t, s, 0, 0)
	}
	return d.mismatch(d.level)
}

func (d *decoder) openRecord(n node, t uint32, s slot) fault {
	if e := d.open(opRecord, t, s, 0, 0); !e.Ok() {
		return e
	}
	w, e := d.push((n.fieldCount()+7)/8, d.fr.at)
	d.fr.base = w
	return e
}

// open reads the `[` or `{` at pos and makes it the frame.
func (d *decoder) open(o op, ty uint32, s slot, aux, next uint32) fault {
	d.openAt(o, ty, s, aux, next, d.pos)
	d.pos++
	return fault{}
}

// openAt makes the container at at the frame, a level deeper, keeping its parent's.
func (d *decoder) openAt(o op, ty uint32, s slot, aux, next, at uint32) {
	if d.depth > 0 {
		d.frames[d.depth-1] = d.fr
	}
	d.fr = frame{op: o, space: s.space, floor: uint8(d.t.n), level: uint16(d.level + 1), ty: ty, off: s.off, at: at, base: d.a.TopLen(), next: next, aux: aux}
	d.depth++
}

// close closes the frame, popping the top to base, its length when the frame opened, and
// reloading the parent's frame.
func (d *decoder) close(base uint32) {
	d.a.TruncateTop(base)
	d.depth--
	if d.depth > 0 {
		d.fr = d.frames[d.depth-1]
	}
}

func (d *decoder) int(n node, s slot, c byte) fault {
	k := n.kind()
	at := d.pos
	var neg bool
	var mag uint64
	var code code
	switch {
	case c == '"' && (k == meta.KindS64 || k == meta.KindU64):
		t, e := d.text()
		if !e.Ok() {
			return e
		}
		neg, mag, code = decimal(d.bytes(t))
		d.drop(t)
		if code == codeSyntax {
			code = codeWrongType
		}
	case startsNumber(c):
		x, integer, e := d.number()
		if !e.Ok() {
			return e
		}
		if !integer {
			return fault{codeWrongType, at}
		}
		if neg = x[0] == '-'; neg {
			x = x[1:]
		}
		mag, code = magnitude(x)
	default:
		return d.mismatch(d.level)
	}
	if code != 0 {
		return fault{code, at}
	}
	x, ok := intBits(k, neg, mag)
	if !ok {
		return fault{codeOutOfRange, at}
	}
	d.put(s, x, n.size())
	return fault{}
}

// canonicalNaN and canonicalNaN32 are the quiet NaNs "NaN" decodes to, fixed so every library
// writes the same bits.
const (
	canonicalNaN   = 0x7ff8000000000000
	canonicalNaN32 = 0x7fc00000
)

func (d *decoder) float(n node, s slot, c byte) fault {
	bits := 64
	if n.kind() == meta.KindF32 {
		bits = 32
	}
	var x float64
	at := d.pos
	switch {
	case c == '"':
		t, e := d.text()
		if !e.Ok() {
			return e
		}
		switch b := d.bytes(t); string(b) {
		case "NaN":
			x = math.Float64frombits(canonicalNaN)
		case "Infinity":
			x = math.Inf(1)
		case "-Infinity":
			x = math.Inf(-1)
		default:
			d.drop(t)
			return fault{codeWrongType, at}
		}
		d.drop(t)
	case startsNumber(c):
		text, _, e := d.number()
		if !e.Ok() {
			return e
		}
		x = jsonnum.ParseFloat(text, bits)
		if math.IsInf(x, 0) {
			return fault{codeOutOfRange, at}
		}
	default:
		return d.mismatch(d.level)
	}
	switch {
	case bits == 32 && math.IsNaN(x):
		d.put(s, canonicalNaN32, 4)
	case bits == 32:
		d.put(s, uint64(math.Float32bits(float32(x))), 4)
	default:
		d.put(s, math.Float64bits(x), 8)
	}
	return fault{}
}

func (d *decoder) char(s slot) fault {
	at := d.pos
	t, e := d.text()
	if !e.Ok() {
		return e
	}
	b := d.bytes(t)
	r, size := utf8.DecodeRune(b)
	d.drop(t)
	if len(b) == 0 || size != len(b) {
		return fault{codeWrongLength, at}
	}
	d.put(s, uint64(r), 4)
	return fault{}
}

func (d *decoder) string(s slot) fault {
	p, n, e := d.arenaString()
	if !e.Ok() {
		return e
	}
	if n == 0 {
		p = 1
	}
	d.put(s, uint64(p)|uint64(n)<<32, 8)
	return fault{}
}

// base64 decodes a base64 list's string. The string is unescaped onto the arena's values as a
// string is, then decoded in place there. A fixed-length list's bytes then move to its slot.
func (d *decoder) base64(n node, s slot) fault {
	at := d.pos
	p, size, e := d.arenaString()
	if !e.Ok() {
		return e
	}
	buf := d.a.Buf()
	alphabet, _ := n.base64()
	m, ok := decodeBase64(buf[p:p+size], alphabet)
	if !ok {
		return fault{codeBadBase64, at}
	}
	if n.len() == 0 {
		d.a.SetLen(p + m)
		if m == 0 {
			p = 1
		}
		d.put(s, uint64(p)|uint64(m)<<32, 8)
		return fault{}
	}
	if m != n.len() {
		return fault{codeWrongLength, at}
	}
	if s.space == spaceArena && s.off+m > p {
		panic("laze: a slot after its text")
	}
	copy(d.mem(s)[:m], buf[p:p+m])
	d.a.SetLen(p)
	return fault{}
}

// arenaString unescapes a string straight onto the arena's values, returning its offset and
// length. Nothing else allocates while it's open. Without escapes its body is copied. With escapes
// its raw length is reserved, which unescaping never exceeds, so the closing quote is found first.
func (d *decoder) arenaString() (uint32, uint32, fault) {
	at := d.pos
	body := d.from(at + 1)
	plain, ascii := plainRun(body)
	run := uint32(plain)
	var p, n uint32
	if run < uint32(len(body)) && body[run] == '"' && (ascii || utf8.Valid(body[:run])) {
		if run > arena.MaxListBytes {
			return 0, 0, fault{codeTooLarge, at}
		}
		var ok bool
		if p, ok = d.a.Reserve(run, 1); !ok {
			return 0, 0, fault{codeTooLarge, at}
		}
		copy(d.a.Buf()[p:p+run], body[:run])
		d.a.SetLen(p + run)
		d.pos, n = at+run+2, run
	} else {
		end, ok := d.stringEnd(at, at+1+run)
		if !ok {
			_, _, e := d.unquote(at, nil, arena.MaxListBytes)
			if e.Ok() {
				panic("laze: an unterminated string read")
			}
			return 0, 0, e
		}
		var e fault
		if p, n, e = d.escaped(at, end); !e.Ok() {
			return 0, 0, e
		}
	}
	return p, n, fault{}
}

// escaped unescapes the string at at, whose closing quote is at end, onto the arena's values. When
// the arena can't reserve its raw length, the unescaped length is measured and reserved, so
// escapes never need more room than the value. A syntax error in it is still reported first.
func (d *decoder) escaped(at, end uint32) (uint32, uint32, fault) {
	room := end - at - 1
	start, ok := d.a.Reserve(room, 1)
	if !ok {
		_, n, e := d.unquote(at, nil, arena.MaxListBytes)
		if e.Code == codeSyntax {
			return 0, 0, e
		}
		if start, ok = d.a.Reserve(n, 1); !ok {
			return 0, 0, fault{codeTooLarge, at}
		}
		room = n
	}
	next, n, e := d.unquote(at, d.a.Buf()[start:start+room], arena.MaxListBytes)
	if !e.Ok() {
		return 0, 0, e
	}
	d.a.SetLen(start + n)
	d.pos = next
	return start, n, fault{}
}

func (d *decoder) enum(n node, s slot) fault {
	at := d.pos
	t, e := d.text()
	if !e.Ok() {
		return e
	}
	i, ok := n.find(d.bytes(t))
	d.drop(t)
	if !ok {
		return fault{codeUnknownCase, at}
	}
	d.put(s, uint64(i), n.size())
	return fault{}
}
