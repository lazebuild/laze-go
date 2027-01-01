package lazejson

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/order"
	meta "laze.build/laze/internal/schema"
)

// encOp is what an open encoder frame writes.
type encOp uint8

const (
	encList encOp = iota // and fixed-length lists
	encTuple
	encRecord // and tagged variants
	encCased
	encMap // and entries lists
	encFlags
	encRoot // the value, before it starts
)

// encFrame is an open array or object being encoded.
type encFrame struct {
	op    encOp
	floor uint8  // the models' slots in use when it opened
	ty    uint32 // the container's node; for a tagged variant, its payload record's, or none
	off   uint32 // its inline part; a list or map's first element
	i     uint32 // items or fields done; Flags: flags passed
	n     uint32 // items or fields in all
	j     uint32 // Record: entries written of rest field i
	aux   uint32 // List, Map: the element type. Record: the tagged variant, or none
	skip  uint32 // List, Map: the element size. Record: the field a fallback case's tag fills, or none
	rest  uint32 // Record: the rest field, or none
}

const (
	// tokens is more than the bytes that a step appends to the text beside the strings that wait for room: numbers,
	// punctuation, and a key and a value of at most 21 bytes each.
	tokens = 64
	// spillSize is the least room that the text is written to. A caller's slice with less gets it from the spill.
	spillSize = 2 * tokens
)

// An Encoder encodes one valid value as compact JSON. Reset starts it, and it is then an io.Reader of the text, for
// what takes one, and for a program that sends the text when it can. Marshal writes the text to an io.Writer.
//
// Until its end, the encoder keeps its working state in the arena's free bytes: 149 bytes, 36 for each level of
// the value, and what Marshal says of a list of entries. It adds nothing to the arena's values. Code that adds
// values to the arena meanwhile is fine. What else works in the arena meanwhile, such as a Decoder, has to end
// before the next Read. The encoder gives back what it took when Read returns an error, such as io.EOF. One that is
// given up before that keeps it until the arena is reset.
type Encoder struct {
	// HTML makes the text safe in the script of an HTML page, as MarshalHTML does. Set it after Reset.
	HTML bool

	a     *arena.Arena // nil once the encoder has given back what it took
	out   []byte       // what a Read has written, whose capacity is fixed
	short *[21]byte    // the text of a key or a character that the value doesn't have as a string
	t     models
	v     laze.Value
	mem   []byte // the block of the value's arena
	fr    encFrame
	depth uint32 // the open frames, and 1 before the value starts
	rest  []byte // what the open string still has to write
	then  []byte // the string that follows the open one, if queued
	last  byte   // the last byte of the text before out
	open  bool   // whether a string is open, which the text had no room for
	colon bool   // whether the open string is a key
	keyed bool   // whether the member that the frame is at has its key
	// queued is whether then follows. b64 is whether the open string is the base64 of rest in the alphabet.
	queued, b64 bool
	alphabet    meta.Base64
	code        code // why the encode fails once the open string is written
	meter       meter
	err         error
	sent        int64  // how much of the text is before out
	spill       []byte // spillSize bytes at the end of the arena, for a Read with less room
	left        []byte // what the spill has that no Read has taken
	end         uint32 // the arena's End before the encoder
}

// Reset starts e on the text of v, such as order.VALUE(), and works in a.
func (e *Encoder) Reset(a *laze.Arena, v laze.Value) {
	in := (*arena.Arena)(a)
	// Each field but t, which the root resets, is set. Clearing the encoder through its pointer takes longer.
	e.HTML, e.a, e.out, e.last, e.sent, e.spill, e.left, e.short, e.v, e.mem = false, in, nil, 0, 0, nil, nil, nil, v, nil
	e.fr, e.depth, e.rest, e.then, e.open, e.colon, e.keyed = encFrame{op: encRoot}, 1, nil, nil, false, false, false
	e.queued, e.b64, e.alphabet, e.code, e.meter, e.err, e.end = false, false, 0, 0, meter{}, nil, in.End()
	if v.Arg.Arena != nil {
		e.mem = (*arena.Arena)(v.Arg.Arena).Buf()
	}
	free := in.Free()
	at := len(free) - spillSize - 21
	if at < 0 {
		e.err = &Error{codeTooLarge.String(), 0}
		return
	}
	e.spill, e.short = free[at:][:spillSize], (*[21]byte)(free[at+spillSize:])
	in.SetEnd(e.end - spillSize - 21)
}

// Read writes the next piece of the text to p, as much as surely fits and at most 4 KiB, so it may be up to 64 bytes
// less than p. It pays for the piece before it returns, so the steps bound the work of a Read. Only a p of less than
// 128 bytes gets a copy. After the text, Read returns io.EOF, or what the encode fails with: an *Error, whose Offset is
// the length of the text that was read, or laze.ErrCostLimit if the arena has too few steps.
func (e *Encoder) Read(p []byte) (n int, err error) {
	if len(e.left) == 0 && len(p) >= spillSize {
		n = e.fill(p[:min(len(p), pieceSize)])
	} else {
		if len(e.left) == 0 && len(p) > 0 {
			e.left = e.spill[:e.fill(e.spill)]
		}
		n = copy(p, e.left)
		e.left = e.left[n:]
	}
	if n > 0 || e.err == nil {
		return n, nil
	}
	if e.a != nil {
		e.a.SetEnd(e.end)
		e.a = nil
	}
	return 0, e.err
}

// fill writes the next piece of the text to p, which has room for a step, and returns its length: 0 only if the
// encode has ended.
func (e *Encoder) fill(p []byte) int {
	if e.err != nil {
		return 0
	}
	e.out = p[:0:len(p)]
	for e.err == nil && cap(e.out)-len(e.out) > tokens {
		if e.open {
			if e.more(); e.open {
				break
			}
			continue
		}
		var c code
		switch {
		case e.code != 0:
			e.err = &Error{e.code.String(), e.sent + int64(len(e.out))}
		case e.depth == 0:
			e.err = io.EOF
		case e.fr.op == encRoot:
			e.depth = 0
			c = e.root(e.node(e.t.reset(e.v.Type)), e.v.Arg)
		default:
			e.t.truncate(uint32(e.fr.floor))
			switch e.fr.op { // A table of the steps would make the encoder escape.
			case encList:
				c = e.listStep()
			case encTuple:
				c = e.tupleStep()
			case encRecord:
				c = e.recordStep()
			case encCased:
				c = e.casedStep()
			case encMap:
				c = e.mapStep()
			case encFlags:
				c = e.flagsStep()
			}
		}
		if c != 0 {
			e.code = c
		}
	}
	n := len(e.out)
	if cap(e.out) != len(p) {
		panic("lazejson: a step wrote more than tokens")
	}
	if e.sent += int64(n); !e.meter.pay(e.a, uint64(e.sent)) {
		n, e.err = 0, laze.ErrCostLimit
	}
	if n > 0 {
		e.last = p[n-1]
	}
	e.out = nil
	return n
}

// root is begin for the value x of node n, which has a place only if it passes by one.
func (e *Encoder) root(n node, x laze.Arg) code {
	ptr, length := x.List().Offset(), x.List().Len()
	switch k := n.Kind(); {
	case k == offsets.KindString:
		e.meter.regions = uint64(length)
		e.string(e.mem[ptr:][:length])
		return 0
	case isLeaf(k), k == offsets.KindFlags:
		// A scalar is in no arena, and has its place on the stack.
		at, ok := e.a.Push(8, 1)
		if !ok {
			return codeTooLarge
		}
		e.mem = e.a.Buf()
		binary.LittleEndian.PutUint64(e.mem[at:], x.Bits)
		return e.value(n, at)
	case k == offsets.KindMap, k == offsets.KindList && n.Len() == 0:
		return e.items(n, ptr, length)
	case k == offsets.KindBox:
		n = e.node(e.t.elem(n))
	}
	e.meter.regions = uint64(n.Size())
	return e.begin(n, ptr)
}

func (e *Encoder) node(t uint32) node { return e.t.at(t) }

func (e *Encoder) u32(off uint32) uint32 { return binary.LittleEndian.Uint32(e.mem[off:]) }

func (e *Encoder) u64(off uint32) uint64 { return binary.LittleEndian.Uint64(e.mem[off:]) }

func (e *Encoder) uint(off, size uint32) uint64 {
	switch size {
	case 1:
		return uint64(e.mem[off])
	case 2:
		return uint64(binary.LittleEndian.Uint16(e.mem[off:]))
	case 4:
		return uint64(e.u32(off))
	}
	return e.u64(off)
}

// disc returns the discriminant of the variant or result of node n at off.
func (e *Encoder) disc(n node, off uint32) uint32 { return uint32(e.uint(off, n.DiscSize())) }

// deref returns the node and offset that n at off reaches through boxes. A node that is no box is
// the common case, kept small enough to inline.
func (e *Encoder) deref(n node, off uint32) (node, uint32) {
	if n.Kind() == offsets.KindBox {
		n, off = e.unbox(n, off)
	}
	return n, off
}

func (e *Encoder) unbox(n node, off uint32) (node, uint32) {
	for range maxChain {
		n, off = e.node(e.t.elem(n)), e.u32(off)
		e.meter.regions += uint64(n.Size())
		if n.Kind() != offsets.KindBox {
			return n, off
		}
	}
	panic("laze: a cycle of boxes")
}

// begin writes the value of type t at off, or opens it. Inside a some, a none or a payload-less
// untagged case would write `null`, which decodes as the outer none, so it is unrepresentable.
// Each hop crosses to another cell of mem or another type, so hops are bounded by both.
func (e *Encoder) begin(n node, off uint32) code {
	some := false
	for range len(e.mem) + maxChain {
		switch n.Kind() {
		case offsets.KindBox:
			n, off = e.unbox(n, off)
			continue
		case offsets.KindOption:
			p, ok := off+n.Payload(), e.mem[off] != 0
			if !ok && some {
				return codeUnrepresentable
			}
			if !ok {
				e.out = append(e.out, "null"...)
				return 0
			}
			some, off = true, p
		case offsets.KindVariant:
			if some && n.untagged() && e.t.caseTy(n, e.disc(n, off)) == none {
				return codeUnrepresentable
			}
			return e.value(n, off)
		default:
			return e.value(n, off)
		}
		n = e.node(e.t.elem(n))
	}
	panic("laze: an option chain longer than the value")
}

// isLeaf reports whether k writes one token, a primitive or an enum's name.
func isLeaf(k offsets.Kind) bool { return k <= offsets.KindString || k == offsets.KindEnum }

// leaf writes the value of the leaf n at off.
func (e *Encoder) leaf(n node, off uint32) {
	switch n.Kind() {
	case offsets.KindBool:
		if e.mem[off] != 0 {
			e.out = append(e.out, "true"...)
		} else {
			e.out = append(e.out, "false"...)
		}
	case offsets.KindS8, offsets.KindS16, offsets.KindS32, offsets.KindS64:
		shift := 64 - 8*n.Size()
		x := int64(e.uint(off, n.Size())<<shift) >> shift
		if x < 0 {
			e.int(true, -uint64(x))
		} else {
			e.int(false, uint64(x))
		}
	case offsets.KindU8, offsets.KindU16, offsets.KindU32, offsets.KindU64:
		e.int(false, e.uint(off, n.Size()))
	case offsets.KindF32:
		e.float(float64(math.Float32frombits(e.u32(off))), 32)
	case offsets.KindF64:
		e.float(math.Float64frombits(e.u64(off)), 64)
	case offsets.KindChar:
		e.string(utf8.AppendRune(e.short[:0], rune(e.u32(off))))
	case offsets.KindString:
		e.string(e.str(off))
	case offsets.KindEnum:
		e.string(n.name(uint32(e.uint(off, n.Size()))))
	default:
		panic("laze: not a leaf")
	}
}

func (e *Encoder) value(n node, off uint32) code {
	t := n.ty
	if isLeaf(n.Kind()) {
		e.leaf(n, off)
		return 0
	}
	switch n.Kind() {
	case offsets.KindFlags:
		e.push('[', encFrame{op: encFlags, ty: t, off: off, n: n.nameCount()})
	case offsets.KindList, offsets.KindMap:
		if length := n.Len(); length > 0 {
			return e.items(n, off, length)
		}
		return e.items(n, e.u32(off), e.u32(off+4))
	case offsets.KindRecord:
		e.push('{', encFrame{op: encRecord, ty: t, off: off, n: n.FieldCount(), aux: none, skip: none, rest: n.rest()})
	case offsets.KindTuple:
		e.push('[', encFrame{op: encTuple, ty: t, off: off, n: n.FieldCount()})
	case offsets.KindVariant, offsets.KindResult:
		switch {
		case n.untagged():
			return e.untagged(n, off)
		case n.tag() != nil:
			return e.tagged(n, t, off)
		}
		e.push('{', encFrame{op: encCased, ty: t, off: off})
		e.key(n.name(e.disc(n, off)))
	case offsets.Kind(layout.NodeKindTrusted):
		return codeUnrepresentable
	default:
		panic("laze: option or box not followed")
	}
	return 0
}

func (e *Encoder) str(off uint32) []byte {
	p, n := e.u32(off), e.u32(off+4)
	e.meter.regions += uint64(n)
	return e.mem[p : p+n]
}

// push opens the frame f, a level of the value, keeping its parent on the arena's stack.
func (e *Encoder) push(c byte, f encFrame) {
	e.out = append(e.out, c)
	if p := &e.fr; e.depth > 0 {
		b := e.a.PushFrame()
		if b == nil {
			e.code = codeTooLarge
			return
		}
		b.Put(0, uint32(p.op)|uint32(p.floor)<<8)
		b.Put(1, p.ty)
		b.Put(2, p.off)
		b.Put(3, p.i)
		b.Put(4, p.n)
		b.Put(5, p.j)
		b.Put(6, p.aux)
		b.Put(7, p.skip)
		b.Put(8, p.rest)
	}
	f.floor = uint8(e.t.n)
	e.fr = f
	e.depth++
}

// pop closes the open frame, and goes back to its parent.
func (e *Encoder) pop(c byte) code {
	e.out = append(e.out, c)
	if e.depth--; e.depth > 0 {
		b := e.a.PopFrame()
		w := b.Word(0)
		e.fr = encFrame{encOp(w), uint8(w >> 8), b.Word(1), b.Word(2), b.Word(3), b.Word(4), b.Word(5), b.Word(6), b.Word(7), b.Word(8)}
	}
	return 0
}

// comma writes a comma unless this is the container's first item. A finished value never ends in
// `[` or `{`, so the last byte tells which.
func (e *Encoder) comma() {
	last := e.last
	if n := len(e.out); n > 0 {
		last = e.out[n-1]
	}
	if last != '[' && last != '{' {
		e.out = append(e.out, ',')
	}
}

// key writes a member's key and its colon, after a comma unless it is the container's first. The key may stay
// open.
func (e *Encoder) key(k []byte) {
	e.comma()
	if run, _ := plainRun(k); run == len(k) && run <= cap(e.out)-len(e.out)-tokens && !e.HTML {
		// Most keys are plain and short.
		e.out = append(append(append(e.out, '"'), k...), '"', ':')
		return
	}
	if e.string(k); e.open {
		e.colon = true
	} else {
		e.out = append(e.out, ':')
	}
}

// listStep writes the next element, or every element when they are leaves, which need no frame.
func (e *Encoder) listStep() code {
	fr := e.fr
	if fr.i == fr.n {
		return e.pop(']')
	}
	if el := e.node(fr.aux); isLeaf(el.Kind()) {
		for i := fr.i; i < fr.n; i++ {
			if i > 0 {
				e.out = append(e.out, ',')
			}
			e.leaf(el, fr.off+i*fr.skip)
			if e.open || cap(e.out)-len(e.out) <= tokens {
				e.fr.i = i + 1
				return 0
			}
		}
		return e.pop(']')
	}
	e.fr.i++
	e.comma()
	return e.begin(e.node(fr.aux), fr.off+fr.i*fr.skip)
}

func (e *Encoder) tupleStep() code {
	fr := e.fr
	if fr.i == fr.n {
		return e.pop(']')
	}
	e.fr.i++
	e.comma()
	field := e.t.field(e.node(fr.ty), fr.i)
	return e.begin(e.node(field.ty), fr.off+field.offset)
}

func (e *Encoder) casedStep() code {
	fr := e.fr
	if fr.i == 1 {
		return e.pop('}')
	}
	e.fr.i = 1
	n := e.node(fr.ty)
	if p := e.t.caseTy(n, e.disc(n, fr.off)); p != none {
		return e.begin(e.node(p), fr.off+n.Payload())
	}
	e.out = append(e.out, "null"...)
	return 0
}

// items writes the list or map of node n whose length elements are at ptr, or opens it.
func (e *Encoder) items(n node, ptr, length uint32) code {
	el := e.t.elem(n)
	size := e.node(el).Size()
	if n.Len() == 0 {
		e.meter.regions += uint64(length) * uint64(size)
	}
	switch alphabet, ok := n.base64(); {
	case ok:
		e.base64(alphabet, e.mem[ptr:ptr+length])
	case n.Kind() == offsets.KindMap || n.entries():
		e.push('{', encFrame{op: encMap, ty: n.ty, off: ptr, n: length, aux: el, skip: size})
		if n.entries() {
			return e.entriesUnique(el, ptr, length, size)
		}
	default:
		e.push('[', encFrame{op: encList, ty: n.ty, off: ptr, n: length, aux: el, skip: size})
	}
	return 0
}

func (e *Encoder) mapStep() code {
	fr := e.fr
	if fr.i == fr.n {
		return e.pop('}')
	}
	return e.entry(fr.aux, fr.off+fr.i*fr.skip, restOf{}, &e.fr.i)
}

// entriesUnique checks an entries list for a repeated key before any member is written. It takes
// one ascending pass, or else sorts a permutation on the arena's stack, 4 bytes for each entry. The
// repeat reported is the first entry, in list order, to repeat an earlier key, written as the next
// member. It pays for the list first, so the steps bound the work of the check.
func (e *Encoder) entriesUnique(el, ptr, n, size uint32) code {
	if !e.meter.pay(e.a, uint64(e.sent)+uint64(len(e.out))) {
		e.err = laze.ErrCostLimit
		return 0
	}
	path := e.t.keyPath(el)
	keyOf := func(o uint32) key { return path.key(e.mem, e.mem[o:]) }
	ascending := true
	for i := uint32(1); i < n && ascending; i++ {
		ascending = order.Compare(keyOf(ptr+(i-1)*size), keyOf(ptr+i*size)) < 0
	}
	if ascending {
		return 0
	}
	end := e.a.End()
	perm, ok := e.a.Push(4*n, 1)
	if !ok {
		return codeTooLarge
	}
	e.a.SetEnd(end)
	words := e.a.Buf()[perm:end]
	for i := range n {
		order.SetWord(words, i, ptr+i*size)
	}
	order.Sort(words, func(a, b uint32) bool {
		c := order.Compare(keyOf(a), keyOf(b))
		return c < 0 || c == 0 && a < b
	})
	o, repeat := firstRepeat(words, keyOf, func(a, b uint32) bool { return a < b })
	if !repeat {
		return 0
	}
	e.key(keyText(keyOf(o), e.short))
	return codeDuplicateKey
}

// restOf is a rest entry's context: its record, and the tagged variant, or none.
type restOf struct {
	rest    bool
	rec     node
	variant uint32
}

// entry writes the member of the entry of type el at off, and then counts it in done. As a rest entry, its key is
// checked after it is written, against the record's names and the variant's tag.
func (e *Encoder) entry(el, off uint32, rest restOf, done *uint32) code {
	path := e.t.keyPath(el)
	k := keyText(path.key(e.mem, e.mem[off:]), e.short)
	if !e.keyed {
		if e.meter.regions += path.regions; path.kind == offsets.KindString {
			e.meter.regions += uint64(len(k))
		}
		if e.key(k); e.open {
			e.keyed = true
			return 0
		}
	}
	e.keyed = false
	*done++
	if rest.rest {
		tag := rest.variant != none && bytes.Equal(k, e.node(rest.variant).tag())
		if _, named := rest.rec.find(k); tag || named {
			return codeDuplicateKey
		}
	}
	r, roff := e.deref(e.node(el), off)
	vf := e.t.field(r, 1)
	return e.begin(e.node(vf.ty), roff+vf.offset)
}

// recordStep writes the next member of a record: a present field, or the next entry of a rest
// field. Fields that write nothing, none options and finished rest fields, are passed over.
func (e *Encoder) recordStep() code {
	fr := e.fr
	i, j := fr.i, fr.j
	if i == fr.n {
		return e.pop('}')
	}
	r := e.node(fr.ty)
	mem, rest := r.s.Mem, fr.rest
	names := list(mem, r.json()[offsets.NodeJsonNames:], 8)
	for ; i < fr.n; i, j = i+1, 0 {
		if i == fr.skip {
			continue
		}
		e.t.truncate(uint32(fr.floor))
		field, regions, again := e.t.field(r, i), e.meter.regions, e.keyed || j > 0
		u, at := e.deref(e.node(field.ty), fr.off+field.offset)
		if again {
			e.meter.regions = regions // The step before counted the field.
		}
		if i != rest {
			if u.Kind() == offsets.KindOption && e.mem[at] == 0 {
				continue
			}
			if !e.keyed {
				if e.key(str(mem, names[i*8:])); e.open {
					e.fr.i, e.keyed = i, true
					return 0
				}
			}
			e.keyed = false
			if !isLeaf(u.Kind()) {
				e.fr.i = i + 1
				return e.begin(u, at)
			}
			e.leaf(u, at)
			if e.open || cap(e.out)-len(e.out) <= tokens {
				e.fr.i = i + 1
				return 0
			}
			continue
		}
		el := e.t.elem(u)
		ptr, length, size := e.u32(at), e.u32(at+4), e.node(el).Size()
		if j < length {
			if !again {
				e.meter.regions += uint64(length) * uint64(size)
				if u.Kind() == offsets.KindList {
					if err := e.entriesUnique(el, ptr, length, size); err != 0 {
						return err
					}
				}
			}
			e.fr.i = i
			return e.entry(el, ptr+j*size, restOf{true, r, fr.aux}, &e.fr.j)
		}
	}
	return e.pop('}')
}

// tagged writes a tagged variant: a shorthand string when the payload writes no member, else an
// object whose first member is the tag, then the payload record's members.
func (e *Encoder) tagged(n node, t, off uint32) code {
	tag, i := n.tag(), e.disc(n, off)
	p := e.t.caseTy(n, i)
	name, skip := n.name(i), none
	hasPayload := p != none
	var r node
	var roff uint32
	floor := e.t.n
	if hasPayload {
		r, roff = e.deref(e.node(p), off+n.Payload())
		floor = e.t.n
		if n.fallback() == i {
			fi, _ := r.find(tag)
			field := e.t.field(r, fi)
			_, so := e.deref(e.node(field.ty), roff+field.offset)
			name, skip = e.str(so), fi
			if _, named := n.find(name); named {
				return codeUnrepresentable
			}
			e.t.truncate(floor)
		}
	}
	regions := e.meter.regions
	if n.shorthand() && (!hasPayload || e.bare(r, roff, skip)) {
		e.string(name)
		return 0
	}
	e.meter.regions = regions
	e.t.truncate(floor)
	fr := encFrame{op: encRecord, ty: none, aux: t, skip: skip, rest: none}
	if hasPayload {
		fr.ty, fr.off, fr.n, fr.rest = r.ty, roff, r.FieldCount(), r.rest()
	}
	e.push('{', fr)
	e.key(tag)
	e.string(name)
	return 0
}

// bare reports whether the record n at off writes no member, leaving out field skip. It counts the regions of one
// that does so.
func (e *Encoder) bare(n node, off, skip uint32) bool {
	floor, rest := e.t.n, n.rest()
	for i := range n.FieldCount() {
		if i == skip {
			continue
		}
		e.t.truncate(floor)
		f := e.t.field(n, i)
		ft, at := e.deref(e.node(f.ty), off+f.offset)
		if i == rest {
			if e.u32(at+4) != 0 {
				return false
			}
			continue
		}
		if ft.Kind() != offsets.KindOption || e.mem[at] != 0 {
			return false
		}
	}
	return true
}

// untagged writes an untagged payload. The payload is unrepresentable where its JSON would be a
// string that decodes as another case, or as none.
func (e *Encoder) untagged(n node, off uint32) code {
	i := e.disc(n, off)
	p := e.t.caseTy(n, i)
	if p == none {
		e.out = append(e.out, "null"...)
		return 0
	}
	po := off + n.Payload()
	u, uo := e.deref(e.node(p), po)
	c := n.class(3)
	other := c != none && c != i
	var quoted bool
	switch u.Kind() {
	case offsets.KindS64:
		x := int64(e.u64(uo))
		quoted = other && (x > jsonnum.SafeMax || x < -jsonnum.SafeMax)
	case offsets.KindU64:
		quoted = other && e.u64(uo) > jsonnum.SafeMax
	case offsets.KindF32:
		x := float64(math.Float32frombits(e.u32(uo)))
		quoted = math.IsNaN(x) || math.IsInf(x, 0)
	case offsets.KindF64:
		x := math.Float64frombits(e.u64(uo))
		quoted = math.IsNaN(x) || math.IsInf(x, 0)
	}
	if quoted {
		return codeUnrepresentable
	}
	return e.begin(u, uo)
}

// flagsStep writes the names of the flags that are set, as far as the text has room.
func (e *Encoder) flagsStep() code {
	fr := e.fr
	n := e.node(fr.ty)
	bits := e.uint(fr.off, n.Size())
	for i := fr.i; i < fr.n; i++ {
		if bits>>i&1 == 1 {
			e.comma()
			if e.string(n.name(i)); e.open || cap(e.out)-len(e.out) <= tokens {
				e.fr.i = i + 1
				return 0
			}
		}
	}
	return e.pop(']')
}

// string starts the string s, which is UTF-8, and writes as much of it as there is room for. A string that
// starts while one is open waits for it.
func (e *Encoder) string(s []byte) {
	if e.open {
		e.then, e.queued = s, true
		return
	}
	e.out = append(e.out, '"')
	if rest := e.text(s); len(rest) > 0 {
		e.rest, e.open = rest, true
		return
	}
	e.out = append(e.out, '"')
}

// base64 starts the string of b in an alphabet.
func (e *Encoder) base64(alphabet meta.Base64, b []byte) {
	e.out = append(e.out, '"')
	e.rest, e.open, e.b64, e.alphabet = b, true, true, alphabet
	e.more()
}

// more writes on in the open string, and closes it if there is room for all of it.
func (e *Encoder) more() {
	if e.b64 {
		// Every part but the last is whole groups, so only the last is padded.
		n := min(len(e.rest), max(0, cap(e.out)-len(e.out)-tokens)/4*3)
		e.out = base64Encodings[e.alphabet].AppendEncode(e.out, e.rest[:n])
		e.rest = e.rest[n:]
	} else {
		e.rest = e.text(e.rest)
	}
	if len(e.rest) > 0 {
		return
	}
	e.out = append(e.out, '"')
	if e.colon {
		e.out = append(e.out, ':')
	}
	e.open, e.colon, e.b64 = false, false, false
	if e.queued {
		e.queued = false
		e.string(e.then)
	}
}

// text writes the start of s, the body of a string, quoted as spec/json.md says, as far as there is room
// for it beside tokens. It returns the rest of s.
func (e *Encoder) text(s []byte) []byte {
	for len(s) > 0 {
		room := cap(e.out) - len(e.out) - tokens
		if room <= 0 {
			break
		}
		if e.HTML {
			out, rest := htmlescape.Append(e.out[:len(e.out):len(e.out)+room], htmlescape.JSON, s)
			if len(rest) == len(s) {
				break
			}
			e.out, s = e.out[:len(out)], rest
			continue
		}
		part := s[:min(len(s), room)]
		run, _ := plainRun(part)
		e.out = append(e.out, part[:run]...)
		if s = s[run:]; run < len(part) {
			e.out = appendEscape(e.out, s[0])
			s = s[1:]
		}
	}
	return s
}

// appendEscape appends c, which a string can't hold as it is, as it is escaped.
func appendEscape(out []byte, c byte) []byte {
	const hex = "0123456789abcdef"
	switch c {
	case '"', '\\':
		return append(out, '\\', c)
	case '\n':
		return append(out, '\\', 'n')
	case '\r':
		return append(out, '\\', 'r')
	case '\t':
		return append(out, '\\', 't')
	case '\b':
		return append(out, '\\', 'b')
	case '\f':
		return append(out, '\\', 'f')
	}
	return append(out, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
}

// int writes an integer as a number up to 2^53 - 1, and otherwise as a string.
func (e *Encoder) int(neg bool, m uint64) { e.out = jsonnum.AppendInt(e.out, neg, m) }

// float writes x as ECMAScript's Number::toString does for its width, or a string for NaN or an
// infinity.
func (e *Encoder) float(x float64, bits int) { e.out = jsonnum.AppendFloat(e.out, x, bits) }
