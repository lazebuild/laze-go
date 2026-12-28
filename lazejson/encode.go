package lazejson

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"unicode/utf8"

	"laze.build/laze"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/layout"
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

// encoder is one Marshal call's state. Its frames are fixed and reused unzeroed, as clearing 2 KiB
// per call would cost a small value's encode a quarter of its time.
type encoder struct {
	t   models
	mem []byte
	out []byte
	// out is given up once it holds hold bytes: to w, or if w is nil to n, which counts it.
	hold int
	w    io.Writer
	err  error // w's error
	// html writes strings through the script escapes (Encoder). count, with it, writes each string
	// as "" and counts the strings' text in n.
	html, count bool
	n           uint64 // the bytes written or counted
	free        []byte // where an entries list's keys sort
	sorts       int    // the most bytes of free that one took
	frames      [maxDepth]encFrame
	depth       uint32
}

// countAt and pieceAt are the output held before it is given up, when it is counted and when it is
// written. countSize and pieceSize are the sizes of the buffers that hold it.
const (
	countAt   = 64
	countSize = 512
	pieceAt   = 4 << 10
	pieceSize = 8 << 10
)

// chunk is how much of a string or of base64 bytes is written at a time, a multiple of 3 so that
// base64 pads only its end.
const chunk = 3 << 8

// tokens is more than the bytes that one step writes beside strings and base64: numbers and punctuation.
const tokens = 256

// A piece's buffer holds a chunk with each byte escaped, which this checks as it compiles.
const _ = uint(pieceSize - 6*chunk - 2*tokens)

// write encodes the value at v of type t to w, gathering pieces at the start of work's memory and sorting
// in the rest, which w may use while it writes. It returns a failure's code, or w's error.
func (e *encoder) write(t laze.Type, v laze.View, w io.Writer, work *laze.Work) (code, error) {
	memory := work.Memory
	if len(memory) < pieceSize {
		e.n = 0
		return codeTooLarge, nil
	}
	work.Memory = memory[pieceSize:]
	e.w, e.n = w, 0
	defer func() { work.Memory, e.w, e.err = memory, nil, nil }()
	out, c := e.encode(t, v, memory[:0:pieceSize], work.Memory)
	e.n += uint64(len(out))
	if c == 0 {
		e.give(out)
	}
	return c, e.err
}

// give writes b to w, unless w has failed.
func (e *encoder) give(b []byte) {
	if e.err != nil {
		return
	}
	n, err := e.w.Write(b)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	e.err = err
}

// encode appends the value at v of type t to out, and returns out as far as it got and a failure's
// code. It sorts in free.
func (e *encoder) encode(t laze.Type, v laze.View, out, free []byte) ([]byte, code) {
	e.t.reset(t.Linked)
	e.mem, e.out, e.free, e.depth = v.Arena.Bytes(), out, free, 0
	switch {
	case e.w != nil:
		e.hold = pieceAt
	case e.count:
		e.hold = countAt
	default:
		e.hold = math.MaxInt
	}
	c := e.run(e.t.chase(t.Index), v.Offset)
	out = e.out
	e.mem, e.out, e.free = nil, nil, nil
	return out, c
}

func (e *encoder) run(ty, off uint32) code {
	if c := e.begin(e.node(ty), off); c != 0 {
		return c
	}
	for e.depth > 0 {
		f := e.depth - 1
		e.t.truncate(uint32(e.frames[f].floor))
		var c code
		switch e.frames[f].op {
		case encList:
			c = e.listStep(f)
		case encTuple:
			c = e.tupleStep(f)
		case encRecord:
			c = e.recordStep(f)
		case encCased:
			c = e.casedStep(f)
		case encMap:
			c = e.mapStep(f)
		}
		if c != 0 {
			return c
		}
		if len(e.out) >= e.hold && !e.drop() {
			return codeRefused
		}
	}
	return 0
}

// drop writes or counts out and drops it, but its last byte, which comma reads. It reports false if w
// has failed.
func (e *encoder) drop() bool {
	n := len(e.out) - 1
	e.n += uint64(n)
	if e.w != nil {
		e.give(e.out[:n])
	}
	e.out[0] = e.out[n]
	e.out = e.out[:1]
	return e.err == nil
}

// room gives up what out holds if it is written, and has no room for n more bytes and the tokens of a step.
func (e *encoder) room(n int) {
	if e.w != nil && cap(e.out)-len(e.out) < n+tokens {
		e.drop()
	}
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
func (e *encoder) disc(n node, off uint32) uint32 { return uint32(e.uint(off, n.discSize())) }

// deref returns the node and offset that n at off reaches through boxes. A node that is no box is
// the common case, kept small enough to inline.
func (e *encoder) deref(n node, off uint32) (node, uint32) {
	if n.kind() == meta.KindBox {
		n, off = e.unbox(n, off)
	}
	return n, off
}

func (e *encoder) unbox(n node, off uint32) (node, uint32) {
	for range maxChain {
		n, off = e.node(e.t.elem(n)), e.u32(off)
		if n.kind() != meta.KindBox {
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
		switch n.kind() {
		case meta.KindBox:
			off = e.u32(off)
		case meta.KindOption:
			p, ok := off+n.payloadOffset(), e.mem[off] != 0
			if !ok && some {
				return codeUnrepresentable
			}
			if !ok {
				e.out = append(e.out, "null"...)
				return 0
			}
			some, off = true, p
		case meta.KindVariant:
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
func isLeaf(k meta.Kind) bool { return k <= meta.KindString || k == meta.KindEnum }

// leaf writes the value of the leaf n at off.
func (e *encoder) leaf(n node, off uint32) {
	switch n.kind() {
	case meta.KindBool:
		if e.mem[off] != 0 {
			e.out = append(e.out, "true"...)
		} else {
			e.out = append(e.out, "false"...)
		}
	case meta.KindS8, meta.KindS16, meta.KindS32, meta.KindS64:
		shift := 64 - 8*n.size()
		x := int64(e.uint(off, n.size())<<shift) >> shift
		if x < 0 {
			e.int(true, -uint64(x))
		} else {
			e.int(false, uint64(x))
		}
	case meta.KindU8, meta.KindU16, meta.KindU32, meta.KindU64:
		e.int(false, e.uint(off, n.size()))
	case meta.KindF32:
		e.float(float64(math.Float32frombits(e.u32(off))), 32)
	case meta.KindF64:
		e.float(math.Float64frombits(e.u64(off)), 64)
	case meta.KindChar:
		var buf [utf8.UTFMax]byte
		e.string(utf8.AppendRune(buf[:0], rune(e.u32(off))))
	case meta.KindString:
		e.string(e.str(off))
	case meta.KindEnum:
		e.string(n.name(uint32(e.uint(off, n.size()))))
	default:
		panic("laze: not a leaf")
	}
}

func (e *encoder) value(n node, off uint32) code {
	t := n.ty
	if isLeaf(n.kind()) {
		e.leaf(n, off)
		return 0
	}
	switch k := n.kind(); k {
	case meta.KindFlags:
		return e.flags(n, off)
	case meta.KindList, meta.KindMap:
		if k == meta.KindMap || n.entries() {
			return e.openMap(n, t, off)
		}
		ptr, length := off, n.len()
		if length == 0 {
			ptr, length = e.u32(off), e.u32(off+4)
		}
		if alphabet, ok := n.base64(); ok {
			if e.count {
				e.n += uint64(base64Encodings[alphabet].EncodedLen(int(length)))
				e.out = append(e.out, '"', '"')
				return 0
			}
			e.room(2 * chunk)
			e.out = append(e.out, '"')
			b := e.mem[ptr : ptr+length]
			for e.w != nil && len(b) > chunk {
				e.out = base64Encodings[alphabet].AppendEncode(e.out, b[:chunk])
				if b = b[chunk:]; len(e.out) >= e.hold && !e.drop() {
					return codeRefused
				}
			}
			e.out = base64Encodings[alphabet].AppendEncode(e.out, b)
			e.out = append(e.out, '"')
			return 0
		}
		e.open('[', encFrame{op: encList, ty: t, off: ptr, n: length, aux: e.t.elem(n), skip: e.node(e.t.elem(n)).size()})
	case meta.KindRecord:
		e.open('{', encFrame{op: encRecord, ty: t, off: off, n: n.fieldCount(), aux: none, skip: none, rest: n.rest()})
	case meta.KindTuple:
		e.open('[', encFrame{op: encTuple, ty: t, off: off, n: n.fieldCount()})
	case meta.KindVariant, meta.KindResult:
		switch {
		case n.untagged():
			return e.untagged(n, off)
		case n.tag() != nil:
			return e.tagged(n, t, off)
		}
		e.open('{', encFrame{op: encCased, ty: t, off: off})
		e.key(n.name(e.disc(n, off)))
	case meta.Kind(layout.NodeKindTrusted):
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

// open opens the frame f, a level of the value, so a valid value opens at most maxDepth.
func (e *encoder) open(c byte, f encFrame) {
	e.out = append(e.out, c)
	f.floor = uint8(e.t.n)
	e.frames[e.depth] = f
	e.depth++
}

func (e *encoder) close(c byte) code {
	e.out = append(e.out, c)
	e.depth--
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
	run, _ := plainRun(k)
	if e.html || e.count || run < len(k) || run > chunk {
		e.comma()
		e.string(k)
		e.out = append(e.out, ':')
		return
	}
	e.room(len(k))
	out := e.out
	if last := out[len(out)-1]; last != '[' && last != '{' {
		out = append(out, ',')
	}
	out = append(append(out, '"'), k...)
	e.out = append(out, '"', ':')
}

// listStep writes the next element, or every element when they are leaves, which need no frame.
func (e *encoder) listStep(f uint32) code {
	fr := e.frames[f]
	if fr.i == fr.n {
		return e.close(']')
	}
	if el := e.node(fr.aux); isLeaf(el.kind()) {
		for i := range fr.n {
			if i > 0 {
				e.out = append(e.out, ',')
			}
			e.leaf(el, fr.off+i*fr.skip)
			if len(e.out) >= e.hold && !e.drop() {
				return codeRefused
			}
		}
		e.frames[f].i = fr.n
		return e.close(']')
	}
	e.frames[f].i++
	e.comma()
	return e.begin(e.node(fr.aux), fr.off+fr.i*fr.skip)
}

func (e *encoder) tupleStep(f uint32) code {
	fr := e.frames[f]
	if fr.i == fr.n {
		return e.close(']')
	}
	e.frames[f].i++
	e.comma()
	field := e.t.field(e.node(fr.ty), fr.i)
	return e.begin(e.node(field.ty), fr.off+field.offset)
}

func (e *encoder) casedStep(f uint32) code {
	fr := e.frames[f]
	if fr.i == 1 {
		return e.close('}')
	}
	e.frames[f].i = 1
	n := e.node(fr.ty)
	if p := e.t.caseTy(n, e.disc(n, fr.off)); p != none {
		return e.begin(e.node(p), fr.off+n.payloadOffset())
	}
	e.out = append(e.out, "null"...)
	return 0
}

func (e *encoder) openMap(n node, t, off uint32) code {
	el := e.t.elem(n)
	size := e.node(el).size()
	ptr, length := e.u32(off), e.u32(off+4)
	e.open('{', encFrame{op: encMap, ty: t, off: ptr, n: length, aux: el, skip: size})
	if n.kind() == meta.KindList {
		return e.entriesUnique(el, ptr, length, size)
	}
	return 0
}

func (e *encoder) mapStep(f uint32) code {
	fr := e.frames[f]
	if fr.i == fr.n {
		return e.close('}')
	}
	e.frames[f].i++
	return e.entry(fr.aux, fr.off+fr.i*fr.skip, restOf{})
}

// entriesUnique checks an entries list for a repeated key before any member is written. It takes
// one ascending pass, or else sorts a permutation in the free space, 4 bytes for each entry, and
// fails with too_large if that can't hold them. The repeat reported is the first entry, in list
// order, to repeat an earlier key, written as the next member.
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
	if uint64(len(e.free)) < 4*uint64(n) {
		return codeTooLarge
	}
	words := e.free[:4*n]
	e.sorts = max(e.sorts, len(words))
	for i := range n {
		order.SetWord(words, i, ptr+i*size)
	}
	order.Sort(words, func(a, b uint32) bool {
		c := order.Compare(keyOf(a), keyOf(b))
		return c < 0 || c == 0 && a < b
	})
	o, repeat := firstRepeat(words, keyOf)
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
func (e *encoder) recordStep(f uint32) code {
	fr := e.frames[f]
	i, j := fr.i, fr.j
	if i == fr.n {
		return e.close('}')
	}
	r := e.node(fr.ty)
	mem, rest := r.s.mem, fr.rest
	names := list(mem, r.json()[atNames:], 8)
	for ; i < fr.n; i, j = i+1, 0 {
		if i == fr.skip {
			continue
		}
		e.t.truncate(uint32(fr.floor))
		field := e.t.field(r, i)
		u, at := e.deref(e.node(field.ty), fr.off+field.offset)
		if i != rest {
			if u.kind() == meta.KindOption && e.mem[at] == 0 {
				continue
			}
			e.key(str(mem, names[i*8:]))
			if !isLeaf(u.kind()) {
				e.frames[f].i = i + 1
				return e.begin(u, at)
			}
			e.leaf(u, at)
			if len(e.out) >= e.hold && !e.drop() {
				return codeRefused
			}
			continue
		}
		el := e.t.elem(u)
		ptr, length, size := e.u32(at), e.u32(at+4), e.node(el).size()
		if j < length {
			if j == 0 && u.kind() == meta.KindList {
				if err := e.entriesUnique(el, ptr, length, size); err != 0 {
					return err
				}
			}
			e.frames[f].i, e.frames[f].j = i, j+1
			return e.entry(el, ptr+j*size, restOf{true, r, fr.aux})
		}
	}
	e.frames[f].i = i
	return e.close('}')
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
		r, roff = e.deref(e.node(p), off+n.payloadOffset())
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
		fr.ty, fr.off, fr.n, fr.rest = r.ty, roff, r.fieldCount(), r.rest()
	}
	e.open('{', fr)
	e.key(tag)
	e.string(name)
	return 0
}

// bare reports whether the record n at off writes no member, leaving out field skip.
func (e *encoder) bare(n node, off, skip uint32) bool {
	floor, rest := e.t.n, n.rest()
	for i := range n.fieldCount() {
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
		if ft.kind() != meta.KindOption || e.mem[at] != 0 {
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
	po := off + n.payloadOffset()
	u, uo := e.deref(e.node(p), po)
	c := n.class(3)
	other := c != none && c != i
	var quoted bool
	switch u.kind() {
	case meta.KindS64:
		x := int64(e.u64(uo))
		quoted = other && (x > jsonnum.SafeMax || x < -jsonnum.SafeMax)
	case meta.KindU64:
		quoted = other && e.u64(uo) > jsonnum.SafeMax
	case meta.KindF32:
		x := float64(math.Float32frombits(e.u32(uo)))
		quoted = math.IsNaN(x) || math.IsInf(x, 0)
	case meta.KindF64:
		x := math.Float64frombits(e.u64(uo))
		quoted = math.IsNaN(x) || math.IsInf(x, 0)
	}
	if quoted {
		return codeUnrepresentable
	}
	return e.begin(e.node(p), po)
}

func (e *encoder) flags(n node, off uint32) code {
	bits := e.uint(off, n.size())
	e.out = append(e.out, '[')
	for i := range n.nameCount() {
		if bits>>i&1 == 1 {
			e.comma()
			e.string(n.name(i))
			if len(e.out) >= e.hold && !e.drop() {
				return codeRefused
			}
		}
	}
	e.out = append(e.out, ']')
	return 0
}

// string writes s, which is UTF-8, quoted as spec/json.md says, with plain runs copied whole and
// the rest escaped.
func (e *encoder) string(s []byte) {
	switch {
	case e.count:
		e.n += htmlescape.JSONStringLen(s) - 2
		e.out = append(e.out, '"', '"')
		return
	case e.html:
		e.out = htmlescape.AppendJSONString(e.out, s)
		return
	}
	e.room(6 * min(len(s), chunk))
	e.out = append(e.out, '"')
	for e.w != nil && len(s) > chunk {
		e.out = appendEscaped(e.out, s[:chunk])
		s = s[chunk:]
		if e.room(6 * chunk); e.err != nil {
			return
		}
	}
	e.out = append(appendEscaped(e.out, s), '"')
}

// appendEscaped appends s with what a string can't hold as it is escaped. Each escape is of one byte,
// so s may be a string cut anywhere.
func appendEscaped(out, s []byte) []byte {
	const hex = "0123456789abcdef"
	for i := 0; i < len(s); i++ {
		run, _ := plainRun(s[i:])
		out = append(out, s[i:i+run]...)
		if i += run; i == len(s) {
			break
		}
		switch c := s[i]; c {
		case '"', '\\':
			out = append(out, '\\', c)
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		case '\b':
			out = append(out, '\\', 'b')
		case '\f':
			out = append(out, '\\', 'f')
		default:
			out = append(out, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
		}
	}
	return out
}

// int writes an integer as a number up to 2^53 - 1, and otherwise as a string.
func (e *encoder) int(neg bool, m uint64) { e.out = jsonnum.AppendInt(e.out, neg, m) }

// float writes x as ECMAScript's Number::toString does for its width, or a string for NaN or an
// infinity.
func (e *encoder) float(x float64, bits int) { e.out = jsonnum.AppendFloat(e.out, x, bits) }
