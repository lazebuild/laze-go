package lazejson

import (
	"encoding/binary"
	"math"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/offsets"
)

// op is what an open frame decodes. Those from opRecord on are objects.
type op uint8

const (
	opList  op = iota
	opTuple    // a tuple or fixed-length list
	opFlags
	opRecord
	opTagged // a tagged variant's payload record, whose tag member is not one of its fields
	opTag    // a tagged variant's object, until its tag is read
	opCased
	opMap
	opEntries
)

// frame is an open array or object being decoded.
type frame struct {
	op    op
	floor uint8  // the models' slots in use when it opened
	level uint8  // the container's level (spec layout.md Validation)
	ty    uint32 // the container's node; Record, Tagged: the record's, or none for a case without payload; Tag: the variant's
	off   uint32
	at    uint32 // offset of the `[` or `{`
	base  uint32 // the arena's End when it opened; Record, Tagged: after its seen bitset, the item at base
	count uint32 // items or members read
	next  uint32 // Record: predicted field. List, Map, fixed list: element size. Cased: 1 once read
	aux   uint32 // List, Map, fixed list: element type. Tagged: the variant. Cased: the case
	dup   uint32 // Record, Tagged: offset of the first repeated member's value, or 0
}

// pushFrame keeps the frame f, a parent of the open one, on the arena's stack.
func (d *Decoder) pushFrame(f *frame) bool {
	b := d.a.PushFrame()
	if b == nil {
		return false
	}
	b.Put(0, uint32(f.op)|uint32(f.floor)<<8|uint32(f.level)<<16)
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

func (d *Decoder) popFrame() frame {
	b := d.a.PopFrame()
	w := b.Word(0)
	return frame{op(w), uint8(w >> 8), uint8(w >> 16), b.Word(1), b.Word(2), b.Word(3), b.Word(4), b.Word(5), b.Word(6), b.Word(7), b.Word(8)}
}

// phase is what the text has next.
type phase uint8

const (
	phOpen  phase = iota // after `[` or `{`: an item or a member, or the closing byte
	phNext               // after a value: `,` or the closing byte, and after the last value the end of the text
	phKey                // a member's key
	phColon              // the `:` after it
	phValue
)

// A Decoder decodes one JSON text as a value of one type. Reset starts it, Write gives it the text a piece at a
// time, of any length, and Value ends the text. It calls no code, so the pieces can come from anywhere, such as
// the frames of a connection. Decode is the loop that gives it what an io.Reader reads, and says what a decode
// takes of the arena.
//
// Between two pieces the decoder keeps what it has of the value in the arena: the value so far at the end of the
// arena's values, and its working state at the other end of the free bytes. Code that adds values to the arena
// meanwhile is fine. What else works in the arena meanwhile, such as an Encoder, has to end before the next
// piece. Call Value also to give a decode up, since that gives back what the decoder took.
type Decoder struct {
	a         *arena.Arena
	in        []byte // the text in the window, which is its capacity, at the end of the arena
	base, pos uint32 // the offset in the text where in starts, and the byte of in that is read next
	ended     bool   // whether the text ends where the window does
	key       text   // the key of the member whose value is next, or none
	t         models
	buf       []byte // the arena's block
	fr        frame
	depth     uint32 // the open frames
	level     uint32 // the level of the value holding the one begin decodes next
	phase     phase
	str       quoted
	num       numeral
	skip      skipping
	ty        laze.Type
	root      uint32 // the offset of the value's inline part
	mark      arena.Mark
	meter     meter
	err       error
}

// text is a string that the decoder looks at before it places it. It is in the window, or at the offset at of
// the arena's values, which is 0 for one in the window.
type text struct {
	b  []byte
	at uint32
}

const (
	// maxBytes is the most bytes of a text, since offsets are uint32.
	maxBytes = math.MaxUint32
	// windowSize is the most bytes of the text that a decode has at a time: the longest number, of 16 KiB, and the
	// byte after it, which ends it.
	windowSize = 16<<10 + 1
)

// Reset starts d on a text that holds a value of t, which it adds to a's values.
func (d *Decoder) Reset(a *laze.Arena, t laze.Type) {
	in := (*arena.Arena)(a)
	free, mark := in.Free(), in.Mark()
	window := min(windowSize, len(free)/4)
	// Each field but t, which the root resets, is set. Clearing the decoder through its pointer takes longer.
	d.a, d.in, d.base, d.pos, d.ended, d.key = in, free[len(free)-window:][:0], 0, 0, false, text{}
	d.buf, d.fr, d.depth, d.level, d.phase, d.str, d.num = in.Buf(), frame{}, 0, 0, phValue, quoted{}, numeral{}
	d.skip, d.ty, d.mark, d.meter, d.err = skipping{}, t, mark, meter{}, nil
	in.SetEnd(in.End() - uint32(window))
	n := d.node(d.t.reset(t))
	var ok bool
	if d.root, ok = in.Alloc(n.Size(), n.Align()); !ok || window == 0 {
		d.end(fault{codeTooLarge, 0})
		return
	}
	if t.Pass() == laze.PassPlace && n.Kind() != offsets.KindBox {
		d.meter.regions = uint64(n.Size())
	}
}

// AvailableBuffer returns an empty buffer with the capacity that the decoder has room for, until the next
// Write. Write copies nothing if it is given what was read into it.
func (d *Decoder) AvailableBuffer() []byte { return d.in[len(d.in):] }

// Write gives the decoder the next piece of the text, and decodes as much of the text as it has. It fails with an
// *Error once the text is wrong, or with laze.ErrCostLimit once the arena has too few steps, and from then on. Then
// the arena's values are as they were at Reset.
func (d *Decoder) Write(p []byte) (n int, err error) {
	if d.ended {
		panic("laze: Write after Value")
	}
	for len(p) > 0 && d.err == nil {
		room := d.in[len(d.in):cap(d.in)]
		k := int(min(uint64(len(p)), uint64(len(room)), maxBytes-uint64(d.base)-uint64(len(d.in))))
		if k == 0 {
			d.end(fault{codeTooLarge, maxBytes})
			break
		}
		if &room[0] != &p[0] {
			copy(room, p[:k])
		}
		d.in, p, n = d.in[:len(d.in)+k], p[k:], n+k
		e := d.run()
		if m := len(d.key.b); m > 0 && d.key.at == 0 {
			// The next piece may go where the key is. The values have room for it, as quote checked.
			free := d.a.Free()[:m]
			copy(free, d.key.b)
			d.key = text{free, d.a.Len()}
			d.a.SetLen(d.a.Len() + uint32(m))
		}
		if d.pos > 0 && (int(d.pos) == len(d.in) || len(d.in) == cap(d.in)) {
			d.in = d.in[:copy(d.in, d.in[d.pos:])]
			d.base, d.pos = d.base+d.pos, 0
		}
		if e.Ok() && len(d.in) == cap(d.in) {
			// What is read next, such as an escape, is longer than the window.
			e = fault{codeTooLarge, d.base}
		}
		if !e.Ok() || !d.meter.pay(d.a, uint64(d.here())) {
			d.end(e)
		}
	}
	return n, d.err
}

// Value ends the text and returns its value, or the error that it fails with. The decoder is done after it,
// until the next Reset.
func (d *Decoder) Value() (laze.Value, error) {
	if !d.ended {
		// The text is over also for a decode that failed, so that a Write after this is one mistake, not two.
		if d.ended = true; d.err == nil {
			d.end(d.run())
		}
	}
	if d.err != nil {
		return laze.Value{}, d.err
	}
	return d.ty.At(laze.View{Arena: (*laze.Arena)(d.a), Offset: d.root}), nil
}

// end ends the decode, which fails with e unless it is Ok, or for want of steps whether or not it is. It gives back
// what the decode took of the arena. A decode that fails drops what it added.
func (d *Decoder) end(e fault) {
	switch {
	case !d.meter.pay(d.a, uint64(d.here())):
		d.err = laze.ErrCostLimit
	case !e.Ok():
		d.err = &Error{e.Code.String(), int64(e.Offset)}
	}
	d.mark.OK = d.err == nil
	d.in = nil
	d.a.Release(&d.mark)
}

// run decodes the text that the window has, up to where it needs more of it. Each turn reads a byte at least, but
// for one that finds a wrong type, which the next turn reads.
func (d *Decoder) run() fault {
	for turns := 2*len(d.in) + 2; ; turns-- {
		if turns < 0 {
			panic("laze: a step read no byte")
		}
		if d.str.open {
			if e := d.unquote(); !e.Ok() || d.str.open {
				return e
			}
			continue
		}
		c := d.peek()
		if int(d.pos) == len(d.in) && !d.ended {
			return fault{}
		}
		if d.phase <= phNext {
			object := d.fr.op >= opRecord
			switch {
			case d.skip.on:
				object = d.skip.objects&1 == 1
			case d.depth == 0:
				if int(d.pos) < len(d.in) {
					return d.syntax()
				}
				return fault{}
			}
			if c == ']' && !object || c == '}' && object {
				d.pos++
				var e fault
				if d.skip.on {
					d.skip.depth--
					d.skip.objects >>= 1
					e = d.skipped()
				} else {
					d.phase = phNext
					d.t.truncate(uint32(d.fr.floor))
					e = d.step(text{}, false)
				}
				if !e.Ok() {
					return e
				}
				continue
			}
			if d.phase == phNext {
				if c != ',' {
					return d.syntax()
				}
				d.pos++
			}
			if !d.skip.on {
				d.fr.count++
			}
			d.phase = phValue
			if object {
				d.phase = phKey
			}
			if c = d.peek(); int(d.pos) == len(d.in) && !d.ended {
				return fault{}
			}
		}
		if d.phase == phKey {
			if c != '"' {
				return d.syntax()
			}
			if e := d.quote(node{}, 0); !e.Ok() || d.str.open {
				return e
			}
			if c = d.peek(); int(d.pos) == len(d.in) && !d.ended {
				return fault{}
			}
		}
		if d.phase == phColon {
			if c != ':' {
				return d.syntax()
			}
			d.pos++
			d.phase = phValue
			if c = d.peek(); int(d.pos) == len(d.in) && !d.ended {
				return fault{}
			}
		}
		// A value is next. A number or a literal is read once the window has all of it.
		switch {
		case startsNumber(c):
			if d.num = d.scan(d.num); !d.num.done {
				return fault{}
			}
		case len(d.in)-int(d.pos) < len("false") && !d.ended && literals[c] != "":
			return fault{}
		}
		d.phase = phNext
		var e fault
		switch {
		case !d.skip.on && d.depth == 0:
			e = d.begin(d.t.reset(d.ty), d.root)
		case !d.skip.on:
			k := d.key
			d.key = text{}
			d.t.truncate(uint32(d.fr.floor))
			e = d.step(k, true)
		case c == '{' || c == '[':
			if d.skip.open+d.skip.depth >= maxDepth {
				return fault{codeDepthLimit, d.here()}
			}
			d.pos++
			d.skip.depth++
			d.skip.objects = d.skip.objects<<1 | uint64(c>>5&1)
			d.phase = phOpen
		case c == '"':
			e = d.quote(node{}, 0)
		default:
			if word := literals[c]; word != "" {
				e = d.lit(word)
			} else {
				_, _, e = d.number()
			}
			if e.Ok() {
				e = d.skipped()
			}
		}
		if !e.Ok() {
			return e
		}
	}
}

// step decodes the member with key k or the item that is next in the frame, or with more false closes the frame.
func (d *Decoder) step(k text, more bool) fault {
	switch d.fr.op {
	case opList:
		return d.listStep(more)
	case opTuple:
		return d.tupleStep(more)
	case opFlags:
		return d.flagsStep(more)
	case opRecord, opTagged:
		if !more {
			return d.closeRecord()
		}
		return d.recordMember(k)
	case opTag:
		return d.tagStep(k, more)
	case opCased:
		return d.casedStep(k, more)
	}
	return d.mapStep(k, more)
}

func (d *Decoder) node(t uint32) node { return d.t.at(t) }

// here returns the offset of the byte that is read next.
func (d *Decoder) here() uint32 { return d.base + d.pos }

// drop gives back the bytes that t has in the values, if they are the last of them.
func (d *Decoder) drop(t text) {
	if t.at != 0 && d.a.Len() == t.at+uint32(len(t.b)) {
		d.a.SetLen(t.at)
	}
}

// push pushes n zero bytes on the arena's stack, returning their offset.
func (d *Decoder) push(n, at uint32) (uint32, fault) {
	w, ok := d.a.Push(n, 1)
	if !ok {
		return 0, fault{codeTooLarge, d.at(at)}
	}
	return w, fault{}
}

func (d *Decoder) put(s uint32, x uint64, n uint32) {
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
func (d *Decoder) testAndSet(s uint32, i uint32) bool {
	b := &d.buf[s+i/8]
	m := byte(1) << (i % 8)
	was := *b&m != 0
	*b |= m
	return was
}

func (d *Decoder) seen(i uint32) bool { return d.testAndSet(d.fr.base, i) }

// at returns at, or here for none, which is the value being decoded, as every caller has peeked it.
func (d *Decoder) at(at uint32) uint32 {
	if at == none {
		return d.here()
	}
	return at
}

// unbox follows the boxes from t at s, allocating each payload cell, zeroed.
func (d *Decoder) unbox(t, s, at uint32) (uint32, uint32, fault) {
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
		d.meter.regions += uint64(e.Size())
		d.put(s, uint64(cell), 4)
		s = cell
	}
	panic("laze: a cycle of boxes")
}

// place makes t, which text returned last, a string of the value. It returns its inline bits: pointer, then
// length.
func (d *Decoder) place(t text) uint64 {
	n := uint32(len(t.b))
	if n == 0 {
		return 1
	}
	if t.at == 0 {
		t.at = d.a.Len()
		d.a.SetLen(t.at + uint32(copy(d.a.Free(), t.b)))
	}
	d.meter.regions += uint64(n)
	return uint64(t.at) | uint64(n)<<32
}

// begin decodes the value at pos, which the caller has peeked, as type t into s, whose bytes are
// zero. It decodes a scalar whole, or a container up to its `[` or `{`, opening its frame. It fails
// depth_limit first if the value, or a payload it reaches, has a height that takes it past level
// maxDepth. Options, boxes and untagged variants read no token, so following them is bounded by
// node counts instead. Imports form no cycle, so a chain longer than its schema's node count has
// met a node again and reads nothing.
func (d *Decoder) begin(t uint32, s uint32) fault {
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

func (d *Decoder) value(t uint32, s uint32, c byte) fault {
	n := d.node(t)
	switch k := n.Kind(); {
	case c == '"':
		if k >= offsets.KindS64 && k <= offsets.KindString || k == offsets.KindEnum ||
			k == offsets.KindVariant && n.shorthand() || k == offsets.KindList && n.hasBase64() {
			return d.quote(n, s)
		}
	case k == offsets.KindBool && c == 't':
		e := d.lit("true")
		if e.Ok() {
			d.put(s, 1, 1)
		}
		return e
	case k == offsets.KindBool && c == 'f':
		return d.lit("false")
	case isInt(k) && startsNumber(c):
		at := d.here()
		x, integer, e := d.number()
		if !e.Ok() {
			return e
		}
		if !integer {
			return fault{codeWrongType, at}
		}
		neg := x[0] == '-'
		if neg {
			x = x[1:]
		}
		mag, code := magnitude(x)
		return d.int(n, s, neg, mag, code, at)
	case (k == offsets.KindF32 || k == offsets.KindF64) && startsNumber(c):
		at := d.here()
		text, _, e := d.number()
		if !e.Ok() {
			return e
		}
		x := jsonnum.ParseFloat(text, int(8*n.Size()))
		if math.IsInf(x, 0) {
			return fault{codeOutOfRange, at}
		}
		d.float(n, s, x)
		return fault{}
	case c == '{' && k == offsets.KindVariant && n.tag() != nil:
		return d.open(opTag, t, s, 0, 0)
	case c == '{' && (k == offsets.KindVariant || k == offsets.KindResult):
		return d.open(opCased, t, s, 0, 0)
	case c == '{' && k == offsets.KindRecord:
		return d.openRecord(n, t, s)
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

// strung takes the string k that started at the offset at: a key, a part of skipped JSON, a tagged variant's tag,
// or the value of node n at s.
func (d *Decoder) strung(k text, at uint32, n node, s uint32) fault {
	switch {
	case d.phase == phKey:
		d.key, d.phase = k, phColon
		return fault{}
	case d.skip.on:
		return d.skipped()
	case d.fr.op == opTag:
		return d.tagged(k, at)
	}
	switch kind := n.Kind(); kind {
	case offsets.KindString:
		d.put(s, d.place(k), 8)
	case offsets.KindChar:
		r, size := utf8.DecodeRune(k.b)
		if size == 0 || size != len(k.b) {
			return fault{codeWrongLength, at}
		}
		d.drop(k)
		d.put(s, uint64(r), 4)
	case offsets.KindEnum, offsets.KindFlags:
		i, ok := n.find(k.b)
		if !ok {
			return fault{codeUnknownCase, at}
		}
		d.drop(k)
		if kind == offsets.KindEnum {
			d.put(s, uint64(i), n.Size())
		} else if d.testAndSet(s, i) {
			return fault{codeDuplicateFlag, at}
		}
	case offsets.KindS64, offsets.KindU64:
		neg, mag, code := decimal(k.b)
		d.drop(k)
		if code == codeSyntax {
			code = codeWrongType
		}
		return d.int(n, s, neg, mag, code, at)
	case offsets.KindF32, offsets.KindF64:
		var x float64
		switch string(k.b) {
		case "NaN":
			x = math.Float64frombits(canonicalNaN)
		case "Infinity":
			x = math.Inf(1)
		case "-Infinity":
			x = math.Inf(-1)
		default:
			return fault{codeWrongType, at}
		}
		d.drop(k)
		d.float(n, s, x)
	case offsets.KindVariant:
		return d.shorthand(n, s, k, at)
	default:
		return d.base64(n, s, k, at)
	}
	return fault{}
}

func (d *Decoder) openRecord(n node, t uint32, s uint32) fault {
	if e := d.open(opRecord, t, s, 0, 0); !e.Ok() {
		return e
	}
	w, e := d.push((n.FieldCount()+7)/8, d.fr.at)
	d.fr.base = w
	return e
}

// open reads the `[` or `{` at pos and makes it the frame, a level deeper, keeping its parent's.
func (d *Decoder) open(o op, ty uint32, s uint32, aux, next uint32) fault {
	at := d.here()
	if d.depth > 0 && !d.pushFrame(&d.fr) {
		return fault{codeTooLarge, at}
	}
	d.fr = frame{op: o, floor: uint8(d.t.n), level: uint8(d.level + 1), ty: ty, off: s, at: at, base: d.a.End(), next: next, aux: aux}
	d.pos++
	d.depth++
	d.phase = phOpen
	return fault{}
}

// close closes the frame, popping the stack to base, its End when the frame opened, and then the parent's
// frame.
func (d *Decoder) close(base uint32) {
	d.a.SetEnd(base)
	d.depth--
	if d.depth > 0 {
		d.fr = d.popFrame()
	}
}

// int writes the integer of sign neg and magnitude mag, which was at the offset at, to s. code is why it has none.
func (d *Decoder) int(n node, s uint32, neg bool, mag uint64, code code, at uint32) fault {
	if code != 0 {
		return fault{code, at}
	}
	x, ok := intBits(n.Kind(), neg, mag)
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

// float writes x to s, a float of n's width.
func (d *Decoder) float(n node, s uint32, x float64) {
	switch {
	case n.Size() == 4 && math.IsNaN(x):
		d.put(s, canonicalNaN32, 4)
	case n.Size() == 4:
		d.put(s, uint64(math.Float32bits(float32(x))), 4)
	default:
		d.put(s, math.Float64bits(x), 8)
	}
}

// base64 decodes the string k of a base64 list, in place in the arena's values, where quote put it. A
// fixed-length list's bytes then move to its slot.
func (d *Decoder) base64(n node, s uint32, k text, at uint32) fault {
	p := k.at
	alphabet, _ := n.base64()
	m, ok := decodeBase64(k.b, alphabet)
	if !ok {
		return fault{codeBadBase64, at}
	}
	if n.Len() == 0 {
		d.a.SetLen(p + m)
		d.meter.regions += uint64(m)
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
