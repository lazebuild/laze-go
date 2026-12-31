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
)

// encFrame is an open array or object being encoded.
type encFrame struct {
	op    encOp
	floor uint8  // the models' slots in use when it opened
	ty    uint32 // the container's node; for a tagged variant, its payload record's, or none
	off   uint32 // its inline part; a list or map's first element
	i     uint32 // items or fields done
	n     uint32 // items or fields in all
	j     uint32 // Record: entries written of rest field i
	aux   uint32 // List, Map: the element type. Record: the tagged variant, or none
	skip  uint32 // List, Map: the element size. Record: the field a fallback case's tag fills, or none
	rest  uint32 // Record: the rest field, or none
}

// encoder is one Marshal call's state. The frames that the open one is in are on the arena's stack.
type encoder struct {
	output
	t     models
	mem   []byte // the block of the value's arena
	html  bool   // whether strings are written through the script escapes
	fr    encFrame
	depth uint32 // the open frames
}

// marshal writes v's text to w.
func marshal(w io.Writer, a *laze.Arena, v laze.Value, html bool) error {
	in := (*arena.Arena)(a)
	mark := in.Mark()
	defer in.Release(&mark)
	e := encoder{html: html}
	if v.Arg.Arena != nil {
		e.mem = (*arena.Arena)(v.Arg.Arena).Buf()
	}
	e.start(in, w)
	c := e.run(v)
	if e.err == nil && len(e.out) > 0 {
		e.give(e.out)
	}
	switch {
	case e.err != nil:
		return e.err
	case c != 0:
		return &Error{c.String(), e.sent}
	}
	mark.OK = true
	return nil
}

func (e *encoder) run(v laze.Value) code {
	if e.err != nil {
		return 0
	}
	c := e.root(e.node(e.t.reset(v.Type)), v.Arg)
	for ; c == 0 && e.err == nil && e.depth > 0; e.t.truncate(uint32(e.fr.floor)) {
		e.room()
		switch e.fr.op {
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
		}
	}
	return c
}

// root is begin for the value x of node n, which has a place only if it passes by one.
func (e *encoder) root(n node, x laze.Arg) code {
	ptr, length := x.List().Offset(), x.List().Len()
	switch k := n.Kind(); {
	case k == offsets.KindString:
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
	return e.begin(n, ptr)
}

func (e *encoder) node(t uint32) node { return e.t.at(t) }

func (e *encoder) u32(off uint32) uint32 { return binary.LittleEndian.Uint32(e.mem[off:]) }

func (e *encoder) u64(off uint32) uint64 { return binary.LittleEndian.Uint64(e.mem[off:]) }

func (e *encoder) uint(off, size uint32) uint64 {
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
func (e *encoder) disc(n node, off uint32) uint32 { return uint32(e.uint(off, n.DiscSize())) }

// deref returns the node and offset that n at off reaches through boxes. A node that is no box is
// the common case, kept small enough to inline.
func (e *encoder) deref(n node, off uint32) (node, uint32) {
	if n.Kind() == offsets.KindBox {
		n, off = e.unbox(n, off)
	}
	return n, off
}

func (e *encoder) unbox(n node, off uint32) (node, uint32) {
	for range maxChain {
		n, off = e.node(e.t.elem(n)), e.u32(off)
		if n.Kind() != offsets.KindBox {
			return n, off
		}
	}
	panic("laze: a cycle of boxes")
}

// begin writes the value of type t at off, or opens it. Inside a some, a none or a payload-less
// untagged case would write `null`, which decodes as the outer none, so it is unrepresentable.
// Each hop crosses to another cell of mem or another type, so hops are bounded by both.
func (e *encoder) begin(n node, off uint32) code {
	some := false
	for range len(e.mem) + maxChain {
		switch n.Kind() {
		case offsets.KindBox:
			off = e.u32(off)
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
func (e *encoder) leaf(n node, off uint32) {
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
		var buf [utf8.UTFMax]byte
		e.string(utf8.AppendRune(buf[:0], rune(e.u32(off))))
	case offsets.KindString:
		e.string(e.str(off))
	case offsets.KindEnum:
		e.string(n.name(uint32(e.uint(off, n.Size()))))
	default:
		panic("laze: not a leaf")
	}
}

func (e *encoder) value(n node, off uint32) code {
	t := n.ty
	if isLeaf(n.Kind()) {
		e.leaf(n, off)
		return 0
	}
	switch n.Kind() {
	case offsets.KindFlags:
		return e.flags(n, off)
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

func (e *encoder) str(off uint32) []byte {
	p := e.u32(off)
	return e.mem[p : p+e.u32(off+4)]
}

// push opens the frame f, a level of the value, keeping its parent on the arena's stack.
func (e *encoder) push(c byte, f encFrame) {
	e.out = append(e.out, c)
	if p := &e.fr; e.depth > 0 {
		b := e.a.PushFrame()
		if b == nil {
			e.full()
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
func (e *encoder) pop(c byte) code {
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
func (e *encoder) comma() {
	if last := e.out[len(e.out)-1]; last != '[' && last != '{' {
		e.out = append(e.out, ',')
	}
}

// key writes a member's key and its colon, after a comma unless it is the container's first.
func (e *encoder) key(k []byte) {
	e.comma()
	if run, _ := plainRun(k); run == len(k) && run <= cap(e.out)-len(e.out)-tokens && !e.html {
		// Most keys are plain and short.
		e.out = append(append(append(e.out, '"'), k...), '"', ':')
		return
	}
	e.string(k)
	e.out = append(e.out, ':')
}

// listStep writes the next element, or every element when they are leaves, which need no frame.
func (e *encoder) listStep() code {
	fr := e.fr
	if fr.i == fr.n {
		return e.pop(']')
	}
	if el := e.node(fr.aux); isLeaf(el.Kind()) {
		for i := range fr.n {
			if i > 0 {
				e.out = append(e.out, ',')
			}
			e.leaf(el, fr.off+i*fr.skip)
			if e.room(); e.err != nil {
				return 0
			}
		}
		return e.pop(']')
	}
	e.fr.i++
	e.comma()
	return e.begin(e.node(fr.aux), fr.off+fr.i*fr.skip)
}

func (e *encoder) tupleStep() code {
	fr := e.fr
	if fr.i == fr.n {
		return e.pop(']')
	}
	e.fr.i++
	e.comma()
	field := e.t.field(e.node(fr.ty), fr.i)
	return e.begin(e.node(field.ty), fr.off+field.offset)
}

func (e *encoder) casedStep() code {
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
func (e *encoder) items(n node, ptr, length uint32) code {
	el := e.t.elem(n)
	size := e.node(el).Size()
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

func (e *encoder) mapStep() code {
	fr := e.fr
	if fr.i == fr.n {
		return e.pop('}')
	}
	e.fr.i++
	return e.entry(fr.aux, fr.off+fr.i*fr.skip, restOf{})
}

// entriesUnique checks an entries list for a repeated key before any member is written. It takes
// one ascending pass, or else sorts a permutation on the arena's stack, 4 bytes for each entry. The
// repeat reported is the first entry, in list order, to repeat an earlier key, written as the next
// member.
func (e *encoder) entriesUnique(el, ptr, n, size uint32) code {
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
	var buf [21]byte
	e.key(keyText(keyOf(o), &buf))
	return codeDuplicateKey
}

// restOf is a rest entry's context: its record, and the tagged variant, or none.
type restOf struct {
	rest    bool
	rec     node
	variant uint32
}

// entry writes the member of the entry of type el at off. As a rest entry, its key is checked
// first, against the record's names and the variant's tag.
func (e *encoder) entry(el, off uint32, rest restOf) code {
	var buf [21]byte
	k := keyText(e.t.keyPath(el).key(e.mem, e.mem[off:]), &buf)
	e.key(k)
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
func (e *encoder) recordStep() code {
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
		field := e.t.field(r, i)
		u, at := e.deref(e.node(field.ty), fr.off+field.offset)
		if i != rest {
			if u.Kind() == offsets.KindOption && e.mem[at] == 0 {
				continue
			}
			e.key(str(mem, names[i*8:]))
			if !isLeaf(u.Kind()) {
				e.fr.i = i + 1
				return e.begin(u, at)
			}
			e.leaf(u, at)
			if e.room(); e.err != nil {
				return 0
			}
			continue
		}
		el := e.t.elem(u)
		ptr, length, size := e.u32(at), e.u32(at+4), e.node(el).Size()
		if j < length {
			if j == 0 && u.Kind() == offsets.KindList {
				if err := e.entriesUnique(el, ptr, length, size); err != 0 {
					return err
				}
			}
			e.fr.i, e.fr.j = i, j+1
			return e.entry(el, ptr+j*size, restOf{true, r, fr.aux})
		}
	}
	return e.pop('}')
}

// tagged writes a tagged variant: a shorthand string when the payload writes no member, else an
// object whose first member is the tag, then the payload record's members.
func (e *encoder) tagged(n node, t, off uint32) code {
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
	if n.shorthand() && (!hasPayload || e.bare(r, roff, skip)) {
		e.string(name)
		return 0
	}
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

// bare reports whether the record n at off writes no member, leaving out field skip.
func (e *encoder) bare(n node, off, skip uint32) bool {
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
func (e *encoder) untagged(n node, off uint32) code {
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
	return e.begin(e.node(p), po)
}

func (e *encoder) flags(n node, off uint32) code {
	bits := e.uint(off, n.Size())
	e.out = append(e.out, '[')
	for i := range n.nameCount() {
		if bits>>i&1 == 1 {
			e.comma()
			e.string(n.name(i))
		}
	}
	e.out = append(e.out, ']')
	return 0
}

// string writes s, which is UTF-8, quoted as spec/json.md says.
func (e *encoder) string(s []byte) {
	e.out = append(e.out, '"')
	for e.html && len(s) > 0 && e.err == nil {
		// This makes room for tokens after it.
		e.out, s = htmlescape.Append(e.out, htmlescape.JSON, s)
		e.room()
	}
	for {
		run, _ := plainRun(s)
		b := s[:run]
		if run > cap(e.out)-len(e.out)-tokens {
			b = e.split(b)
		}
		e.out = append(e.out, b...)
		if run == len(s) || e.err != nil {
			break
		}
		e.out = appendEscape(e.out, s[run])
		s = s[run+1:]
	}
	e.out = append(e.out, '"')
}

// base64 writes b as a string in an alphabet.
func (e *encoder) base64(alphabet meta.Base64, b []byte) {
	e.out = append(e.out, '"')
	for len(b) > 0 && e.err == nil {
		e.room()
		// Every part but the last is whole groups, so only the last is padded.
		n := min(len(b), (cap(e.out)-len(e.out))/4*3)
		e.out = base64Encodings[alphabet].AppendEncode(e.out, b[:n])
		b = b[n:]
	}
	e.room()
	e.out = append(e.out, '"')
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
func (e *encoder) int(neg bool, m uint64) { e.out = jsonnum.AppendInt(e.out, neg, m) }

// float writes x as ECMAScript's Number::toString does for its width, or a string for NaN or an
// infinity.
func (e *encoder) float(x float64, bits int) { e.out = jsonnum.AppendFloat(e.out, x, bits) }
