package laze

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"strconv"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
)

// maxDepth is how many levels deep a value nests, counting the records, tuples, lists, maps,
// variants, results and flags values one is in, itself included (spec/layout.md Validation).
const maxDepth = 64

// ValidateError is a validation failure: a code such as "out_of_bounds" and the offset where it
// was found. Every implementation reports the same code and offset for the same bytes.
type ValidateError struct {
	Code   string
	Offset uint32
}

func (e *ValidateError) Error() string {
	return e.Code + " at offset " + strconv.FormatUint(uint64(e.Offset), 10)
}

// Validate checks that v's arena holds a value of v.Type at v.View: its regions are in bounds,
// share no bytes and nest at most 64 levels.
//
// It works in a, which may be v's arena, and takes at most 2 bits for each byte that the value spans and
// 36 bytes for each level that it nests. A failure is a *ValidateError, or ErrTooLarge if a has no room. It
// never panics on bad bytes. It trusts v.Type, as Linked says, and may panic if a layout or a link there is
// wrong.
func Validate(a *Arena, v Value) error {
	x := validator{a: a.in()}
	x.place(v.Type, v.View)
	return x.err
}

type validator struct {
	a   *arena.Arena // where it works: the claims from start on, and the frames on the stack
	buf []byte
	// claims are the claim words, all of which are of a: bit j%64 of byte offset j is bit j%64 of word
	// j/64 - lo.
	claims     []byte
	start, end uint32 // of a, before the walk
	lo         uint32 // the word of buf that claims start at
	err        error
	// measure is whether the value validated before, so that the walk only measures its regions, and claims
	// nothing: their bytes, the start of the lowest and the end of the highest.
	measure   bool
	size      uint64
	low, high uint32
	// links are the schemas on the path through imports to the part being checked, whose own is links[k].
	links [maxModels]*Linked
	k     uint8
}

// frame is the parts left of n values of one type, size bytes apart from off: a record, the
// elements of a list or the entries of a map. Value i is next, and its part at at.
type frame struct {
	ty   uint32 // the values' type, a node of links[k]
	off  uint32
	i, n uint32
	size uint32
	// For stepChecks, the offsets in the layout of a record's first check, of the next and of the
	// end of them. For other steps they are 0, 0 and 1, since a value is its one part.
	first, at, end uint32
	step           step
	level          uint8 // of the value the parts are in: the record for stepChecks, else the list or map
	k              uint8
}

// push keeps f on the stack, with the frames on the path to the part being checked that have parts left.
// Each is of a value a level deeper than the one before.
func (v *validator) push(f *frame) bool {
	b := v.a.PushFrame()
	if b == nil {
		return false
	}
	b.Put(0, f.ty)
	b.Put(1, f.off)
	b.Put(2, f.i)
	b.Put(3, f.n)
	b.Put(4, f.size)
	b.Put(5, f.first)
	b.Put(6, f.at)
	b.Put(7, f.end)
	b.Put(8, uint32(f.step)|uint32(f.level)<<8|uint32(f.k)<<16)
	return true
}

func (v *validator) pop(f *frame) {
	b := v.a.PopFrame()
	f.ty, f.off, f.i, f.n = b.Word(0), b.Word(1), b.Word(2), b.Word(3)
	f.size, f.first, f.at, f.end = b.Word(4), b.Word(5), b.Word(6), b.Word(7)
	w := b.Word(8)
	f.step, f.level, f.k = step(w), uint8(w>>8), uint8(w>>16)
}

// step is what the parts of a frame's values are.
type step uint8

const (
	stepChecks  step = iota // a record's or tuple's checks
	stepElems               // the value itself
	stepEntries             // a map entry's key and value
)

// place checks the value of type t at p. It sets v.err on failure.
func (v *validator) place(t Type, p View) {
	l, ty, ok := v.open(t, p)
	if !ok {
		return
	}
	n := l.nodes.At(ty)
	e := v.region(p.Offset, uint64(le32(n[offsets.NodeSize:])), uint32(n[offsets.NodeAlign]))
	var f frame
	if e == nil && n[offsets.NodePlain] == 0 {
		f, e = v.part(l, ty, p.Offset, 0)
	}
	v.close(f, e)
}

// arg checks x, an argument or a result of the data type t in memory, which passes as pass. It sets v.err on
// failure.
func (v *validator) arg(t Type, pass Pass, x Arg) {
	n := t.node()
	p := x.List()
	switch k := n.kind(); {
	case k == kindBox:
		v.place(t.child(n.elem()), x.View())
	case pass == PassPlace:
		v.place(t, x.View())
	case p.n == 0:
	case isText(k) || k == kindList && t.child(n.elem()).node().kind() == kindU8:
		// One region of bytes shares with none, and may start at 0, as text that passes to wasm does.
		b, end := p.arena.in().Side(p.ptr), uint64(p.ptr)+uint64(p.n)
		switch {
		case end > uint64(len(b)):
			v.err = verr("out_of_bounds", p.ptr)
		case isText(k) && !v.measure && !utf8.Valid(b[p.ptr:end]):
			v.err = verr("bad_utf8", p.ptr)
		}
		v.size, v.low, v.high = uint64(p.n), p.ptr, uint32(end)
	default:
		if l, ty, ok := v.open(t, x.View()); ok {
			v.close(v.items(l, l.nodes.At(ty), p.ptr, p.n, p.ptr, 0))
		}
	}
}

// open readies v for a walk from p, and returns t's data node and its schema, or false if p's arena can't
// hold a value.
func (v *validator) open(t Type, p View) (*Linked, uint32, bool) {
	v.buf = p.Arena.in().Side(p.Offset)
	if len(v.buf) < Reserved {
		v.err = verr("out_of_bounds", 0)
		return nil, 0, false
	}
	v.start, v.end = v.a.Len(), v.a.End()
	v.links[0] = t.Linked
	l, ty := t.Linked, t.Index
	if l.nodes.At(ty)[offsets.NodeShape] == offsets.ShapeBase {
		l, ty = v.follow(l, ty)
	}
	return l, ty, true
}

// close checks the parts of f unless e is set, sets v.err to the walk's error, and gives back what the walk
// took of v.a, but not the claims' bytes, which last until something else is added.
func (v *validator) close(f frame, e *ValidateError) {
	if e == nil && f.n > 0 {
		e = v.run(f)
	}
	if e != nil && v.err == nil {
		v.err = e
	}
	v.a.SetLen(v.start)
	v.a.SetEnd(v.end)
}

func verr(code string, off uint32) *ValidateError { return &ValidateError{code, off} }

// run checks the parts of f, and of each frame they open, depth first.
func (v *validator) run(f frame) *ValidateError {
	for {
		v.k = f.k
		s, ty, off, level := v.links[f.k], f.ty, f.off, uint32(f.level)
		var e *ValidateError
		checked := false
		switch f.step {
		case stepChecks:
			c := (*[offsets.SizeofCheck]byte)(s.nodes.Mem[f.at:])
			f.at += offsets.SizeofCheck
			ty, off, level = le32(c[offsets.CheckType:]), off+le32(c[offsets.CheckOffset:]), level+uint32(c[offsets.CheckLevels])
			// A string, bool, char or option that is none needs nothing of its node, which may be an
			// import stub.
			switch c[offsets.CheckKind] {
			case kindString:
				checked, e = true, v.string(off)
			case kindBool:
				checked, e = true, v.bool(off)
			case kindChar:
				checked, e = true, v.char(off)
			case kindOption:
				checked = v.buf[off] == 0
			}
		case stepElems:
			f.at++
		case stepEntries:
			f.at++
			vo, vt := s.nodes.Field(ty, 1)
			e = v.key(s, ty, off, f.i)
			ty, off = vt, off+vo
			checked = s.nodes.At(vt)[offsets.NodePlain] != 0
		}
		if e != nil {
			return e
		}
		if f.at == f.end {
			f.i, f.at, f.off = f.i+1, f.first, f.off+f.size
		}
		var open frame
		if !checked {
			if open, e = v.part(s, ty, off, level); e != nil {
				return e
			}
		}
		// A frame closes before its last part opens one, so a chain of last parts keeps no frames.
		switch done := f.i == f.n; {
		case open.n > 0:
			if !done && !v.push(&f) {
				return v.full()
			}
			f = open
		case done:
			if v.a.End() == v.end {
				return nil
			}
			v.pop(&f)
		}
	}
}

// part checks the value at off of node ty of s, which is not plain, in a value at level level. It
// follows options, boxes and payloads up to a value with parts, and returns those as a frame, or one
// of no values if there are none.
func (v *validator) part(s *Linked, ty, off, level uint32) (frame, *ValidateError) {
	for {
		if s.nodes.At(ty)[offsets.NodeShape] == offsets.ShapeBase {
			s, ty = v.follow(s, ty)
		}
		n := s.nodes.At(ty)
		switch k := n[offsets.NodeKind]; k {
		case kindBool:
			return frame{}, v.bool(off)
		case kindChar:
			return frame{}, v.char(off)
		case kindString, kindTrusted:
			return frame{}, v.string(off)
		case kindRecord, kindTuple:
			return v.frame(s, ty, off, 1, level), nil
		case kindList, kindMap:
			if size := le32(n[offsets.NodeLen:]); k == kindList && size > 0 {
				return v.frame(s, le32(n[offsets.NodeElem:]), off, size, level+1), nil
			}
			return v.items(s, n, v.u32(off), v.u32(off+4), off, level)
		case kindBox:
			ty = le32(n[offsets.NodeElem:])
			en := s.nodes.At(ty)
			ptr := v.u32(off)
			if ptr == 0 {
				return frame{}, verr("null_box", off)
			}
			if e := v.region(ptr, uint64(le32(en[offsets.NodeSize:])), uint32(en[offsets.NodeAlign])); e != nil {
				return frame{}, e
			}
			off = ptr
		case kindOption:
			switch v.buf[off] {
			case 0:
				return frame{}, nil
			case 1:
				ty, off = le32(n[offsets.NodeElem:]), off+uint32(n[offsets.NodeAlign])
			default:
				return frame{}, verr("bad_discriminant", off)
			}
		case kindVariant, kindResult:
			disc := v.load(off, uint32(n[offsets.NodeDiscSize]))
			if disc >= le32(n[offsets.NodeCases+4:]) {
				return frame{}, verr("bad_discriminant", off)
			}
			payload, ok := s.nodes.Case(ty, disc)
			if !ok {
				return frame{}, nil
			}
			ty, off, level = payload, off+uint32(n[offsets.NodeAlign]), level+1
		case kindEnum:
			if v.load(off, le32(n[offsets.NodeSize:])) >= le32(n[offsets.NodeLabels:]) {
				return frame{}, verr("bad_discriminant", off)
			}
			return frame{}, nil
		case kindFlags:
			if count := le32(n[offsets.NodeLabels:]); count < 32 && v.load(off, le32(n[offsets.NodeSize:]))>>count != 0 {
				return frame{}, verr("bad_flags", off)
			}
			return frame{}, nil
		default:
			panic("laze: a value of a node of kind " + strconv.Itoa(int(k)))
		}
		// A box's target or a payload, a region root.
		switch n := s.nodes.At(ty); {
		case level+uint32(n[offsets.NodeHeight]) > maxDepth:
			return frame{}, verr("depth_limit", off)
		case n[offsets.NodePlain] != 0:
			return frame{}, nil
		}
	}
}

// items claims the region at ptr of the count elements or entries of a value of node n of s, a list
// or a map, and returns their parts. The value is in one at level level, and one too large fails
// at off.
func (v *validator) items(s *Linked, n *[offsets.SizeofNode]byte, ptr, count, off, level uint32) (frame, *ValidateError) {
	ety := le32(n[offsets.NodeElem:])
	en := s.nodes.At(ety)
	size := uint64(count) * uint64(le32(en[offsets.NodeSize:]))
	if size > arena.MaxListBytes {
		return frame{}, verr("too_large", off)
	}
	if e := v.region(ptr, size, uint32(en[offsets.NodeAlign])); e != nil {
		return frame{}, e
	}
	return v.elems(s, ety, ptr, count, n[offsets.NodeKind] == kindMap, level)
}

// elems returns the parts of the n elements from ptr of a list of node ty of s, or with isMap the
// entries of a map whose entry tuple it is, in a value at level level. Their region is claimed.
func (v *validator) elems(s *Linked, ty, ptr, n uint32, isMap bool, level uint32) (frame, *ValidateError) {
	if n == 0 {
		return frame{}, nil
	}
	en := s.nodes.At(ty)
	height := uint32(en[offsets.NodeHeight])
	if isMap {
		// An entry tuple is no level, since its key and value are in the map.
		if level+height > maxDepth {
			vo, _ := s.nodes.Field(ty, 1)
			return frame{}, verr("depth_limit", ptr+vo)
		}
		return frame{k: v.k, ty: ty, off: ptr, n: n, size: le32(en[offsets.NodeSize:]), end: 1, step: stepEntries, level: uint8(level + 1)}, nil
	}
	if level+1+height > maxDepth {
		return frame{}, verr("depth_limit", ptr)
	}
	return v.frame(s, ty, ptr, n, level+1), nil
}

// frame returns the parts of the n values of node ty of s from off, in a value at level level, or
// none if the values are plain.
func (v *validator) frame(s *Linked, ty, off, n, level uint32) frame {
	if s.nodes.At(ty)[offsets.NodeShape] == offsets.ShapeBase {
		s, ty = v.follow(s, ty)
	}
	e := s.nodes.At(ty)
	if e[offsets.NodePlain] != 0 {
		return frame{}
	}
	f := frame{k: v.k, ty: ty, off: off, n: n, size: le32(e[offsets.NodeSize:]), end: 1, step: stepElems, level: uint8(level)}
	if k := e[offsets.NodeKind]; k == kindRecord || k == kindTuple {
		f.first = le32(e[offsets.NodeChecks:])
		f.at, f.end = f.first, f.first+le32(e[offsets.NodeChecks+4:])*offsets.SizeofCheck
		f.step, f.level = stepChecks, f.level+1
	}
	return f
}

// follow returns the data node that reference node ty of s ends at, and its schema.
func (v *validator) follow(s *Linked, ty uint32) (*Linked, uint32) {
	t := Type{s, ty}.follow()
	if t.Linked != s {
		v.k++
		v.links[v.k] = t.Linked
	}
	return t.Linked, t.Index
}

// key checks the key of map entry i, whose entry tuple is node ty of s, at off, then that it is
// greater than the one before. A key is a primitive, whose reference nodes have its kind and size.
func (v *validator) key(s *Linked, ty, off, i uint32) *ValidateError {
	_, kt := s.nodes.Field(ty, 0)
	n := s.nodes.At(kt)
	var e *ValidateError
	switch n[offsets.NodeKind] {
	case kindString:
		e = v.string(off)
	case kindBool:
		e = v.bool(off)
	case kindChar:
		e = v.char(off)
	}
	if e != nil {
		return e
	}
	if i > 0 && v.keyCmp(n[offsets.NodeKind], le32(n[offsets.NodeSize:]), off-le32(s.nodes.At(ty)[offsets.NodeSize:]), off) >= 0 {
		return verr("unsorted_map", off)
	}
	return nil
}

func (v *validator) bool(off uint32) *ValidateError {
	if v.buf[off] > 1 {
		return verr("bad_bool", off)
	}
	return nil
}

func (v *validator) char(off uint32) *ValidateError {
	if c := v.u32(off); c >= 0x110000 || (c >= 0xD800 && c < 0xE000) {
		return verr("bad_char", off)
	}
	return nil
}

func (v *validator) string(off uint32) *ValidateError { return v.text(v.u32(off), v.u32(off+4), off) }

// text checks the text of n bytes at ptr. One too large fails at off.
func (v *validator) text(ptr, n, off uint32) *ValidateError {
	if n > arena.MaxListBytes {
		return verr("too_large", off)
	}
	if e := v.region(ptr, uint64(n), 1); e != nil {
		return e
	}
	if !v.measure && !utf8.Valid(v.buf[ptr:ptr+n]) {
		return verr("bad_utf8", ptr)
	}
	return nil
}

// region checks and claims the bytes a pointer refers to.
func (v *validator) region(off uint32, n uint64, align uint32) *ValidateError {
	switch {
	case off&(align-1) != 0:
		return verr("misaligned", off)
	case uint64(off)+n > uint64(len(v.buf)):
		return verr("out_of_bounds", off)
	}
	if n == 0 {
		return nil
	}
	if v.measure {
		v.size += n
		v.low, v.high = min(v.low, off), max(v.high, off+uint32(n))
		return nil
	}
	return v.claim(off, uint32(n))
}

// full stops the walk with ErrTooLarge.
func (v *validator) full() *ValidateError {
	v.err = ErrTooLarge
	return &errFull
}

var errFull ValidateError

// claim marks the n > 0 bytes at off as used. It fails overlap if any byte already was or is below
// Reserved. On overlap the error ends validation, so leaving the conflicting word unclaimed doesn't
// matter.
func (v *validator) claim(off, n uint32) *ValidateError {
	if off < Reserved {
		return verr("overlap", off)
	}
	end := uint64(off) + uint64(n)
	first, last := off/64, uint32((end+63)/64)
	// Words outside the window, below it too as the subtraction wraps, grow it.
	if words := uint32(len(v.claims) / 8); first-v.lo >= words || last-v.lo > words {
		if !v.cover(first, last) {
			return v.full()
		}
	}
	k, i := 8*int(first-v.lo), uint64(off)
	if last-first == 1 {
		// Most regions are in one word.
		word := v.claims[k : k+8]
		mask := ^uint64(0) >> (64 - n) << (i % 64)
		w := binary.LittleEndian.Uint64(word)
		if w&mask != 0 {
			return verr("overlap", off)
		}
		binary.LittleEndian.PutUint64(word, w|mask)
		return nil
	}
	bits := v.claims[k : 8*int(last-v.lo)]
	// The test lets the compiler drop the bounds checks.
	for k := 0; k+8 <= len(bits); k += 8 {
		bit := i % 64
		take := min(64-bit, end-i)
		mask := ^uint64(0) >> (64 - take) << bit
		w := binary.LittleEndian.Uint64(bits[k:])
		if w&mask != 0 {
			return verr("overlap", off)
		}
		binary.LittleEndian.PutUint64(bits[k:], w|mask)
		i += take
	}
	return nil
}

// cover grows the window to span words [first, last), or reports false if v.a has no room. It at least
// doubles the words up to the last claimed one when it grows down, and up to doubles them within a quarter of
// the free bytes when it grows up. Growing down gives up the free words above them, so the window needs no
// more than twice the words the value spans.
func (v *validator) cover(first, last uint32) bool {
	old := uint32(len(v.claims) / 8)
	if old == 0 {
		v.lo = first
	}
	for old > 0 && binary.LittleEndian.Uint64(v.claims[8*(old-1):]) == 0 {
		old--
	}
	lo, hi := v.lo, max(v.lo+old, last)
	if first < lo {
		lo = min(first, lo-min(lo, old))
	}
	shift, words := v.lo-lo, hi-lo
	room := v.a.End() - v.start
	if 8*uint64(words) > uint64(room) {
		return false
	}
	// So a value laid out upward grows the window a few times, not once a word.
	if shift == 0 {
		words = max(words, min(2*old, room/32))
	}
	bits := v.a.Buf()[v.start:][:8*words]
	if shift > 0 {
		copy(bits[8*shift:], bits[:8*old])
		clear(bits[:8*shift])
	}
	clear(bits[8*(shift+old):])
	v.lo, v.claims = lo, bits
	v.a.SetLen(v.start + 8*words)
	return true
}

func (v *validator) u32(off uint32) uint32 { return le32(v.buf[off:]) }

// load reads a 1, 2 or 4 byte little-endian value. Any other size reads 4.
func (v *validator) load(off, size uint32) uint32 {
	switch size {
	case 1:
		return uint32(v.buf[off])
	case 2:
		return uint32(binary.LittleEndian.Uint16(v.buf[off:]))
	}
	return v.u32(off)
}

// keyCmp orders two valid map keys of kind k and size bytes.
func (v *validator) keyCmp(k uint8, size, a, b uint32) int {
	if k == kindString {
		return bytes.Compare(v.strAt(a), v.strAt(b))
	}
	x, y := v.uint(a, size), v.uint(b, size)
	if isSigned(k) {
		shift := 64 - 8*size
		return cmp.Compare(int64(x<<shift)>>shift, int64(y<<shift)>>shift)
	}
	return cmp.Compare(x, y)
}

func (v *validator) uint(off, size uint32) uint64 {
	var x uint64
	for i := size; i > 0; i-- {
		x = x<<8 | uint64(v.buf[off+i-1])
	}
	return x
}

func (v *validator) strAt(off uint32) []byte {
	ptr, n := v.u32(off), v.u32(off+4)
	return v.buf[ptr : ptr+n]
}
