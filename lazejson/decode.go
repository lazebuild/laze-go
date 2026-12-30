package lazejson

import (
	"encoding/binary"
	"math"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/offsets"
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

// frame is an open array or object being decoded.
type frame struct {
	op    op
	floor uint8  // the models' slots in use when it opened
	level uint8  // the container's level (spec layout.md Validation)
	kept  bool   // Record, Tagged: whether the arena's stack has what a look ahead kept, over the parent's frame
	ty    uint32 // the container's node; Record, Tagged: the record's, or none for a case without payload
	off   uint32
	at    uint32 // offset of the `[` or `{`
	base  uint32 // the arena's End when it opened; Record, Tagged: after its seen bitset, the item at base
	count uint32 // items or members read
	next  uint32 // Record: predicted field. List, Map, fixed list: element size. Cased: 1 once read
	aux   uint32 // List, Map, fixed list: element type. Tagged: the variant. Cased: the case
	dup   uint32 // Record, Tagged: offset of the first repeated member's value, or 0
}

func (f *frame) bitsetLen(fields uint32) uint32 {
	if f.op == opTagged {
		fields++
	}
	return (fields + 7) / 8
}

// pushFrame keeps the frame f, a parent of the open one, on the arena's stack.
func (d *decoder) pushFrame(f *frame) bool {
	b := d.a.PushFrame()
	if b == nil {
		return false
	}
	w := uint32(f.op) | uint32(f.floor)<<8 | uint32(f.level)<<16
	if f.kept {
		w |= 1 << 24
	}
	b.Put(0, w)
	b.Put(1, f.ty)
	b.Put(2, f.off)
	b.Put(3, f.at)
	b.Put(4, f.base)
	b.Put(5, f.count)
	b.Put(6, f.next)
	b.Put(7, f.aux)
	b.Put(8, f.dup)
	return true
}

func (d *decoder) popFrame() frame {
	b := d.a.PopFrame()
	w := b.Word(0)
	return frame{op(w), uint8(w >> 8), uint8(w >> 16), w>>24 != 0, b.Word(1), b.Word(2), b.Word(3), b.Word(4), b.Word(5), b.Word(6), b.Word(7), b.Word(8)}
}

// decoder is one Unmarshal call's state. What it stages, and the frames that the open one is in, are on
// the arena's stack.
type decoder struct {
	input
	t     models
	buf   []byte // the arena's block
	fr    frame
	depth uint32 // the open frames
	level uint32 // the level of the value holding the one begin decodes next
}

// decode decodes the input as a value of t into the arena's values, returning the offset of its inline
// part.
func (d *decoder) decode(t laze.Type) (uint32, fault) {
	ty := d.t.reset(t)
	n := d.node(ty)
	off, ok := d.a.Alloc(n.Size(), n.Align())
	if !ok {
		return 0, fault{codeTooLarge, 0}
	}
	d.peek()
	if e := d.begin(ty, off); !e.Ok() {
		return 0, e
	}
	for steps := uint32(0); d.depth > 0; steps++ {
		if steps > d.here() {
			panic("laze: a step read no token")
		}
		d.t.truncate(uint32(d.fr.floor))
		if e := d.step(); !e.Ok() {
			return 0, e
		}
	}
	if d.peek(); d.pos < uint32(len(d.in)) {
		return 0, d.syntax()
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

// push pushes n zero bytes on the arena's stack, returning their offset.
func (d *decoder) push(n, at uint32) (uint32, fault) {
	w, ok := d.a.Push(n, 1)
	if !ok {
		return 0, fault{codeTooLarge, d.at(at)}
	}
	return w, fault{}
}

func (d *decoder) put(s uint32, x uint64, n uint32) {
	b := d.buf[s:]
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
func (d *decoder) testAndSet(s uint32, i uint32) bool {
	b := &d.buf[s+i/8]
	m := byte(1) << (i % 8)
	was := *b&m != 0
	*b |= m
	return was
}

func (d *decoder) seen(i uint32) bool { return d.testAndSet(d.fr.base, i) }

// at returns at, or here for none, which is the value being decoded, as every caller has peeked it.
func (d *decoder) at(at uint32) uint32 {
	if at == none {
		return d.here()
	}
	return at
}

// unbox follows the boxes from t at s, allocating each payload cell, zeroed.
func (d *decoder) unbox(t, s, at uint32) (uint32, uint32, fault) {
	for range maxChain {
		n := d.node(t)
		if n.Kind() != offsets.KindBox {
			return t, s, fault{}
		}
		t = d.t.elem(n)
		e := d.node(t)
		cell, ok := d.a.Alloc(e.Size(), e.Align())
		if !ok {
			return 0, s, fault{codeTooLarge, d.at(at)}
		}
		d.put(s, uint64(cell), 4)
		s = cell
	}
	panic("laze: a cycle of boxes")
}

// place makes t, which text returned last, a string of the value. It returns its inline bits: pointer, then
// length.
func (d *decoder) place(t text) uint64 {
	n := uint32(len(t.b))
	if n == 0 {
		return 1
	}
	if t.at == 0 {
		t.at = d.a.Len()
		d.a.SetLen(t.at + uint32(copy(d.a.Free(), t.b)))
	}
	return uint64(t.at) | uint64(n)<<32
}

// begin decodes the value at pos, which the caller has peeked, as type t into s, whose bytes are
// zero. It decodes a scalar whole, or a container up to its `[` or `{`, opening its frame. It fails
// depth_limit first if the value, or a payload it reaches, has a height that takes it past level
// maxDepth. Options, boxes and untagged variants read no token, so following them is bounded by
// node counts instead. Imports form no cycle, so a chain longer than its schema's node count has
// met a node again and reads nothing.
func (d *decoder) begin(t uint32, s uint32) fault {
	c := d.peek()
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
		if d.level+n.Height() > maxDepth {
			return fault{codeDepthLimit, d.here()}
		}
		var e fault
		switch n.Kind() {
		case offsets.KindBox:
			t, s, e = d.unbox(t, s, none)
		case offsets.KindOption:
			if c == 'n' {
				return d.lit("null")
			}
			d.put(s, 1, 1)
			s, t = s+n.Payload(), d.t.elem(n)
		case offsets.KindVariant:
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
			d.put(s, uint64(i), n.DiscSize())
			d.level++
			p := d.t.caseTy(n, i)
			if p == none {
				return d.lit("null")
			}
			t, s = p, s+n.Payload()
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

func (d *decoder) value(t uint32, s uint32, c byte) fault {
	n := d.node(t)
	switch k := n.Kind(); {
	case k == offsets.KindBool && c == 't':
		e := d.lit("true")
		if e.Ok() {
			d.put(s, 1, 1)
		}
		return e
	case k == offsets.KindBool && c == 'f':
		return d.lit("false")
	case k == offsets.KindF32 || k == offsets.KindF64:
		return d.float(n, s, c)
	case isInt(k):
		return d.int(n, s, c)
	case c == '"' && k == offsets.KindChar:
		return d.char(s)
	case c == '"' && k == offsets.KindString:
		return d.string(s)
	case c == '"' && k == offsets.KindEnum:
		return d.enum(n, s)
	case c == '"' && k == offsets.KindVariant && n.shorthand():
		return d.shorthand(n, s)
	case c == '{' && k == offsets.KindVariant && n.tag() != nil:
		return d.tagged(t, s)
	case c == '{' && (k == offsets.KindVariant || k == offsets.KindResult):
		return d.open(opCased, t, s, 0, 0)
	case c == '{' && k == offsets.KindRecord:
		return d.openRecord(n, t, s)
	case c == '"' && k == offsets.KindList && n.hasBase64():
		return d.base64(n, s)
	case c == '{' && k == offsets.KindMap, c == '{' && k == offsets.KindList && n.entries():
		o := opMap
		if k == offsets.KindList {
			o = opEntries
		}
		return d.open(o, t, s, d.t.elem(n), d.node(d.t.elem(n)).Size())
	case c == '[' && k == offsets.KindList && !(n.entries() || n.hasBase64()):
		o := opList
		if n.Len() != 0 {
			o = opTuple
		}
		return d.open(o, t, s, d.t.elem(n), d.node(d.t.elem(n)).Size())
	case c == '[' && k == offsets.KindTuple:
		return d.open(opTuple, t, s, 0, 0)
	case c == '[' && k == offsets.KindFlags:
		return d.open(opFlags, t, s, 0, 0)
	}
	return d.mismatch(d.level)
}

func (d *decoder) openRecord(n node, t uint32, s uint32) fault {
	if e := d.open(opRecord, t, s, 0, 0); !e.Ok() {
		return e
	}
	w, e := d.push((n.FieldCount()+7)/8, d.fr.at)
	d.fr.base = w
	return e
}

// open reads the `[` or `{` at pos and makes it the frame.
func (d *decoder) open(o op, ty uint32, s uint32, aux, next uint32) fault {
	d.pos++
	return d.openAt(o, ty, s, aux, next, d.here()-1)
}

// openAt makes the container at at the frame, a level deeper, keeping its parent's.
func (d *decoder) openAt(o op, ty, s, aux, next, at uint32) fault {
	if d.depth > 0 && !d.pushFrame(&d.fr) {
		return fault{codeTooLarge, at}
	}
	d.fr = frame{op: o, floor: uint8(d.t.n), level: uint8(d.level + 1), ty: ty, off: s, at: at, base: d.a.End(), next: next, aux: aux}
	d.depth++
	return fault{}
}

// close closes the frame, popping the stack to base, its End when the frame opened, and then the parent's
// frame.
func (d *decoder) close(base uint32) {
	d.a.SetEnd(base)
	d.depth--
	if d.depth > 0 {
		d.fr = d.popFrame()
	}
}

func (d *decoder) int(n node, s uint32, c byte) fault {
	k := n.Kind()
	at := d.here()
	var neg bool
	var mag uint64
	var code code
	switch {
	case c == '"' && (k == offsets.KindS64 || k == offsets.KindU64):
		t, e := d.text()
		if !e.Ok() {
			return e
		}
		neg, mag, code = decimal(t.b)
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
	d.put(s, x, n.Size())
	return fault{}
}

// canonicalNaN and canonicalNaN32 are the quiet NaNs "NaN" decodes to, fixed so every library
// writes the same bits.
const (
	canonicalNaN   = 0x7ff8000000000000
	canonicalNaN32 = 0x7fc00000
)

func (d *decoder) float(n node, s uint32, c byte) fault {
	bits := 64
	if n.Kind() == offsets.KindF32 {
		bits = 32
	}
	var x float64
	at := d.here()
	switch {
	case c == '"':
		t, e := d.text()
		if !e.Ok() {
			return e
		}
		switch string(t.b) {
		case "NaN":
			x = math.Float64frombits(canonicalNaN)
		case "Infinity":
			x = math.Inf(1)
		case "-Infinity":
			x = math.Inf(-1)
		default:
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

func (d *decoder) char(s uint32) fault {
	at := d.here()
	t, e := d.text()
	if !e.Ok() {
		return e
	}
	r, size := utf8.DecodeRune(t.b)
	if size == 0 || size != len(t.b) {
		return fault{codeWrongLength, at}
	}
	d.drop(t)
	d.put(s, uint64(r), 4)
	return fault{}
}

func (d *decoder) string(s uint32) fault {
	t, e := d.text()
	if !e.Ok() {
		return e
	}
	d.put(s, d.place(t), 8)
	return fault{}
}

// base64 decodes a base64 list's string. The string is unescaped onto the arena's values as a
// string is, then decoded in place there. A fixed-length list's bytes then move to its slot.
func (d *decoder) base64(n node, s uint32) fault {
	at := d.here()
	p, size, e := d.unquote(true)
	if !e.Ok() {
		return e
	}
	alphabet, _ := n.base64()
	m, ok := decodeBase64(d.buf[p:p+size], alphabet)
	if !ok {
		return fault{codeBadBase64, at}
	}
	if n.Len() == 0 {
		d.a.SetLen(p + m)
		if m == 0 {
			p = 1
		}
		d.put(s, uint64(p)|uint64(m)<<32, 8)
		return fault{}
	}
	if m != n.Len() {
		return fault{codeWrongLength, at}
	}
	copy(d.buf[s:s+m], d.buf[p:p+m])
	d.a.SetLen(p)
	return fault{}
}

func (d *decoder) enum(n node, s uint32) fault {
	at := d.here()
	t, e := d.text()
	if !e.Ok() {
		return e
	}
	i, ok := n.find(t.b)
	if !ok {
		return fault{codeUnknownCase, at}
	}
	d.drop(t)
	d.put(s, uint64(i), n.Size())
	return fault{}
}
