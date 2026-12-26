package laze

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"strconv"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/valid"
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
// share no bytes and nest at most 64 levels. It returns the bytes of its regions, its size, which
// sizes the limits of a check of its rules (spec/rules.md Cost).
//
// It marks the bytes it has seen in the free space of work, at most 2 bits for each byte the value
// spans, and leaves work holding the values it held. It allocates only to grow work, and on its
// first call with work, for a stack of 64 frames that work keeps. Keep one work arena per
// goroutine, apart from the arenas that hold values, and validate many values with it.
//
// A failure is a *ValidateError, or ErrTooLarge if work would pass its maximum size. It never
// panics on bad bytes. It trusts v.Type, as Linked says, and may panic if a layout or a link there
// is wrong.
func Validate(work *Arena, v Value) (uint64, error) {
	x := validatorOf(work.in(), nil)
	x.validate(v.Type, v.View.Arena.Bytes(), v.View.Offset)
	if x.err != nil {
		return 0, x.err
	}
	return x.size, nil
}

func init() {
	valid.In = func(l any, index uint32, mem []byte, off uint32, work *arena.Arena, claims valid.Claims) (uint64, uint64, error) {
		x := validatorOf(work, claims)
		x.validate(Type{l.(*Linked), index}, mem, off)
		return x.result()
	}
	valid.List = func(l any, index uint32, mem []byte, ptr, n uint32, work *arena.Arena, claims valid.Claims) (uint64, uint64, error) {
		x := validatorOf(work, claims)
		x.list(Type{l.(*Linked), index}, mem, ptr, n)
		return x.result()
	}
	valid.Measure = func(l any, index uint32, mem []byte, off uint32, work *arena.Arena) (uint64, uint64) {
		x := validatorOf(work, nil)
		x.measure = true
		x.validate(Type{l.(*Linked), index}, mem, off)
		return x.measured()
	}
	valid.MeasureList = func(l any, index uint32, mem []byte, ptr, n uint32, work *arena.Arena) (uint64, uint64) {
		x := validatorOf(work, nil)
		x.measure = true
		x.list(Type{l.(*Linked), index}, mem, ptr, n)
		return x.measured()
	}
	valid.IsContained = isContained
	valid.Append = func(l any, index uint32, mem []byte, dst *arena.Arena) (uint32, error) {
		return appendTo(Type{l.(*Linked), index}, mem, dst)
	}
	valid.Contained = func(l any, index uint32, kind uint8, from *arena.Arena, ptr, n uint32, work, dst *arena.Arena) (*arena.Arena, error) {
		a := Arg{Kind: ArgKind(kind), Value: View{(*Arena)(from), ptr}, List: List{(*Arena)(from), ptr, n}}
		c, err := Type{l.(*Linked), index}.contained(a, (*Arena)(work), (*Arena)(dst))
		return (*arena.Arena)(c), err
	}
}

// isContained is valid.IsContained.
func isContained(l any, index uint32, mem []byte, off uint32, work *arena.Arena) (bool, error) {
	x := validatorOf(work, nil)
	x.validate(Type{l.(*Linked), index}, mem, off)
	if x.err != nil {
		return false, x.err
	}
	return off == Reserved && x.zeroElsewhere(), nil
}

// free is the free space of a work arena, as the memory a validation claims in.
type free struct{ work *arena.Arena }

func (f *free) Grow(n int) ([]byte, bool) {
	f.work.Lendable()
	if !f.work.GrowFree(uint64(n)) {
		return nil, false
	}
	return f.work.Free(), true
}

type validator struct {
	buf    []byte
	space  valid.Claims // where the claims are
	free   free         // the space of a validation that claims in its work arena's free space
	claims []byte       // the claim words: bit j%64 of byte offset j is bit j%64 of word j/64 - lo
	lo     uint32       // the word of buf that claims start at
	words  uint32       // the words claims span
	// The regions claimed: their bytes, the start of the lowest and the end of the highest.
	size      uint64
	low, high uint32
	measure   bool // the value validated before, so the walk only measures it, and claims nothing
	err       error
	// stack holds, in its first depth, the frames on the path to the part being checked, but the
	// innermost, that have parts left. Each is of a value a level deeper than the one before.
	stack [maxDepth]frame
	depth int
	// home is the schema of the innermost frame, and away the one a part of it was imported from.
	home, away nodes
}

// validatorOf returns the validator of work, kept in its Scratch, ready for a walk that claims in
// claims, or in work's free space if claims is nil. A work arena's first validation allocates it.
func validatorOf(work *arena.Arena, claims valid.Claims) *validator {
	v, _ := work.Scratch.(*validator)
	if v == nil {
		v = new(validator)
		work.Scratch = v
	}
	v.free.work, v.space = work, claims
	if claims == nil {
		v.space = &v.free
	}
	v.claims, v.lo, v.words, v.err, v.depth = nil, 0, 0, nil, 0
	v.size, v.low, v.high, v.measure = 0, math.MaxUint32, 0, false
	return v
}

// result returns the value's size and span, or the error that ended the walk.
func (v *validator) result() (size, span uint64, err error) {
	if v.err != nil {
		return 0, 0, v.err
	}
	size, span = v.measured()
	return size, span, nil
}

// measured returns the size and span of a valid value.
func (v *validator) measured() (size, span uint64) { return v.size, uint64(max(v.high, v.low) - v.low) }

// frame is the parts left of n values of one type, size bytes apart from off: a record, the
// elements of a list or the entries of a map. Value i is next, and its part at at.
type frame struct {
	l    *Linked // the values' type, node ty of l
	ty   uint32
	off  uint32
	i, n uint32
	size uint32
	// For stepChecks, the offsets in the layout of a record's first check, of the next and of the
	// end of them. For other steps they are 0, 0 and 1, since a value is its one part.
	first, at, end uint32
	step           step
	level          uint8 // of the value the parts are in: the record for stepChecks, else the list or map
}

// step is what the parts of a frame's values are.
type step uint8

const (
	stepChecks  step = iota // a record's or tuple's checks
	stepElems               // the value itself
	stepEntries             // a map entry's key and value
)

// validate checks the value of type t at off of mem. It sets v.err on failure.
func (v *validator) validate(t Type, mem []byte, off uint32) {
	s, ty, ok := v.start(t, mem)
	if !ok {
		return
	}
	node := s.at(ty)
	e := v.region(off, uint64(le32(node[offsets.NodeSize:])), uint32(node[offsets.NodeAlign]))
	var f frame
	if e == nil && node[offsets.NodePlain] == 0 {
		f, e = v.part(s, ty, off, 0)
	}
	v.finish(f, e)
}

// list checks the list or map of type t whose n elements or entries are at ptr of mem. It sets
// v.err on failure.
func (v *validator) list(t Type, mem []byte, ptr, n uint32) {
	s, ty, ok := v.start(t, mem)
	if !ok {
		return
	}
	v.finish(v.items(s, s.at(ty), ptr, n, ptr, 0))
}

// start readies v for a walk of mem from t, and returns t's data node and its schema, or false if
// mem can't be an arena.
func (v *validator) start(t Type, mem []byte) (*nodes, uint32, bool) {
	if !v.measure && (uint64(len(mem)) > math.MaxUint32 || len(mem) < Reserved) {
		v.err = verr("out_of_bounds", 0)
		return nil, 0, false
	}
	v.buf = mem
	v.home = nodesOf(t.Linked)
	s, ty := &v.home, t.Index
	if s.at(ty)[offsets.NodeShape] == offsets.ShapeBase {
		s, ty = v.follow(s, ty)
	}
	return s, ty, true
}

// finish checks the parts of f unless e is set, and sets v.err to the walk's error.
func (v *validator) finish(f frame, e *ValidateError) {
	if e == nil && f.n > 0 {
		e = v.run(f)
	}
	if e != nil && v.err == nil {
		v.err = e
	}
}

func verr(code string, off uint32) *ValidateError { return &ValidateError{code, off} }

// run checks the parts of f, and of each frame they open, depth first.
func (v *validator) run(f frame) *ValidateError {
	for {
		if v.home.l != f.l {
			v.home = nodesOf(f.l)
		}
		s, ty, off, level := &v.home, f.ty, f.off, uint32(f.level)
		var e *ValidateError
		checked := false
		switch f.step {
		case stepChecks:
			c := (*[offsets.SizeofCheck]byte)(s.mem[f.at:])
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
			vo, vt := s.field(ty, 1)
			e = v.key(s, ty, off, f.i)
			ty, off = vt, off+vo
			checked = s.at(vt)[offsets.NodePlain] != 0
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
			if !done {
				v.stack[v.depth] = f
				v.depth++
			}
			f = open
		case done:
			if v.depth == 0 {
				return nil
			}
			v.depth--
			f = v.stack[v.depth]
		}
	}
}

// part checks the value at off of node ty of s, which is not plain, in a value at level level. It
// follows options, boxes and payloads up to a value with parts, and returns those as a frame, or one
// of no values if there are none.
func (v *validator) part(s *nodes, ty, off, level uint32) (frame, *ValidateError) {
	for {
		if s.at(ty)[offsets.NodeShape] == offsets.ShapeBase {
			s, ty = v.follow(s, ty)
		}
		n := s.at(ty)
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
			en := s.at(ty)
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
			c := s.mem[le32(n[offsets.NodeCases:])+disc*offsets.SizeofCase:]
			if c[0] == 0 {
				return frame{}, nil
			}
			ty, off, level = le32(c[offsets.OptionPayload:]), off+uint32(n[offsets.NodeAlign]), level+1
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
		switch n := s.at(ty); {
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
func (v *validator) items(s *nodes, n *[offsets.SizeofNode]byte, ptr, count, off, level uint32) (frame, *ValidateError) {
	ety := le32(n[offsets.NodeElem:])
	en := s.at(ety)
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
func (v *validator) elems(s *nodes, ty, ptr, n uint32, isMap bool, level uint32) (frame, *ValidateError) {
	if n == 0 {
		return frame{}, nil
	}
	en := s.at(ty)
	height := uint32(en[offsets.NodeHeight])
	if isMap {
		// An entry tuple is no level, since its key and value are in the map.
		if level+height > maxDepth {
			vo, _ := s.field(ty, 1)
			return frame{}, verr("depth_limit", ptr+vo)
		}
		return frame{l: s.l, ty: ty, off: ptr, n: n, size: le32(en[offsets.NodeSize:]), end: 1, step: stepEntries, level: uint8(level + 1)}, nil
	}
	if level+1+height > maxDepth {
		return frame{}, verr("depth_limit", ptr)
	}
	return v.frame(s, ty, ptr, n, level+1), nil
}

// frame returns the parts of the n values of node ty of s from off, in a value at level level, or
// none if the values are plain.
func (v *validator) frame(s *nodes, ty, off, n, level uint32) frame {
	if s.at(ty)[offsets.NodeShape] == offsets.ShapeBase {
		s, ty = v.follow(s, ty)
	}
	e := s.at(ty)
	if e[offsets.NodePlain] != 0 {
		return frame{}
	}
	f := frame{l: s.l, ty: ty, off: off, n: n, size: le32(e[offsets.NodeSize:]), end: 1, step: stepElems, level: uint8(level)}
	if k := e[offsets.NodeKind]; k == kindRecord || k == kindTuple {
		f.first = le32(e[offsets.NodeChecks:])
		f.at, f.end = f.first, f.first+le32(e[offsets.NodeChecks+4:])*offsets.SizeofCheck
		f.step, f.level = stepChecks, f.level+1
	}
	return f
}

// follow returns the data node that reference node ty of s ends at, and its schema.
func (v *validator) follow(s *nodes, ty uint32) (*nodes, uint32) {
	t := Type{s.l, ty}.follow()
	if t.Linked != s.l {
		v.away = nodesOf(t.Linked)
		s = &v.away
	}
	return s, t.Index
}

// key checks the key of map entry i, whose entry tuple is node ty of s, at off, then that it is
// greater than the one before. A key is a primitive, whose reference nodes have its kind and size.
func (v *validator) key(s *nodes, ty, off, i uint32) *ValidateError {
	_, kt := s.field(ty, 0)
	n := s.at(kt)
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
	if i > 0 && v.keyCmp(n[offsets.NodeKind], le32(n[offsets.NodeSize:]), off-le32(s.at(ty)[offsets.NodeSize:]), off) >= 0 {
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

func (v *validator) string(off uint32) *ValidateError {
	ptr, n := v.u32(off), v.u32(off+4)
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
	v.size += n
	v.low, v.high = min(v.low, off), max(v.high, off+uint32(n))
	if v.measure {
		return nil
	}
	return v.claim(off, uint32(n))
}

// errArena stops a walk whose work arena is full, after it set v.err.
var errArena = &ValidateError{}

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
	if first-v.lo >= v.words || last-v.lo > v.words {
		if !v.cover(first, last) {
			v.err = valid.ErrArena
			return errArena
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

// cover grows the window to span words [first, last), or reports false if the work arena has no
// room. It at least doubles the words up to the last claimed one when it grows down, and up to
// doubles them within the room it has when it grows up. Growing down gives up the free words above
// them, so the window needs no more than twice the words the value spans.
func (v *validator) cover(first, last uint32) bool {
	if v.words == 0 {
		v.lo = first
	}
	old := v.words
	for old > 0 && binary.LittleEndian.Uint64(v.claims[8*(old-1):]) == 0 {
		old--
	}
	lo, hi := v.lo, max(v.lo+old, last)
	if first < lo {
		lo = min(first, lo-min(lo, old))
	}
	shift, words := v.lo-lo, hi-lo
	if 8*int(words) > len(v.claims) {
		claims, ok := v.space.Grow(8 * int(words))
		if !ok {
			return false
		}
		v.claims = claims
	}
	// So a value laid out upward grows the window a few times, not once a word.
	if shift == 0 {
		words = max(words, uint32(min(2*int(old), len(v.claims)/8)))
	}
	bits := v.claims[:8*words]
	if shift > 0 {
		copy(bits[8*shift:], bits[:8*old])
		clear(bits[:8*shift])
	}
	clear(bits[8*(shift+old):])
	v.lo, v.words = lo, words
	return true
}

// zeroElsewhere reports whether every byte of the validated memory that no claim covers is 0. It
// reads the claims a word, 64 bytes, at a time.
func (v *validator) zeroElsewhere() bool {
	mem := v.buf
	lo, hi := min(64*int(v.lo), len(mem)), min(64*int(v.lo+v.words), len(mem))
	if !allZero(mem[:lo]) || !allZero(mem[hi:]) {
		return false
	}
	for k := 0; lo+64*k < hi; k++ {
		chunk := mem[lo+64*k : min(lo+64*k+64, hi)]
		w := binary.LittleEndian.Uint64(v.claims[8*k:])
		switch w {
		case ^uint64(0):
			continue
		case 0:
			if !allZero(chunk) {
				return false
			}
			continue
		}
		for i, b := range chunk {
			if b != 0 && w>>i&1 == 0 {
				return false
			}
		}
	}
	return true
}

// allZero reports whether every byte of b is 0.
func allZero(b []byte) bool {
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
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
