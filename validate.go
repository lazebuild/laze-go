package laze

import (
	"encoding/binary"
	"strconv"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/order"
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

// Validate checks that the bytes of v are a value of its type: its regions are in bounds, share no bytes and
// nest at most 64 levels.
//
// It works in a, which may be v's arena. It takes at most 36 bytes for each level that the value nests, and 2
// bits for each byte that it spans. It pays a step for each 8 bytes of the value, and one for each 1024 that it
// spans. A failure is a *ValidateError, ErrTooLarge if a has no room, or ErrCostLimit. It never panics on bad bytes.
// It trusts the type, as Linked says, and may panic if a layout or a link there is wrong.
func Validate[T Typed](a *Arena, v T) error {
	x := v.VALUE()
	switch err := x.Type.check(a, x.Type.Pass(), x.Arg, Reserved); err {
	case errNotValue:
		return verr(badBits(x.Type.Deref().node(), x.Arg.Bits), 0)
	case errNotType:
		panic(noArena)
	default:
		return err
	}
}

// Open validates the value of type t at v, as Validate does, and returns it. It is for the bytes of a value that was
// sent or kept, whose arena OpenArena makes.
func (t Type) Open(a *Arena, v View) (Value, error) {
	x := validator{a: a.in(), low: ^uint32(0)}
	x.place(t, v)
	if err := x.pay(); err != nil {
		return Value{}, err
	}
	return t.At(v), nil
}

type validator struct {
	a   *arena.Arena // where it works: the claims from start on, and the frames on the stack
	buf []byte
	// from is where the bytes start that the value may use, or 0 for Reserved.
	from uint32
	// claims are the claim words, all of which are of a: bit j%64 of word j/64 - lo is for byte j of buf.
	claims     []byte
	start, end uint32 // of a, before the walk
	lo         uint32 // the word that claims start at
	err        error
	// size is the bytes of the regions claimed, low the start of the lowest and high the end of the highest.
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
	e := v.region(p.Offset, uint64(n.Size()), n.Align())
	var f frame
	if e == nil && !n.Plain() {
		f, e = v.part(l, ty, p.Offset, 0)
	}
	v.close(f, e)
}

// arg checks x, an argument or a result of the data type t in memory, which passes as pass. It sets v.err on
// failure.
func (v *validator) arg(t Type, pass Pass, x Arg) {
	n := t.node()
	p := x.List()
	switch k := n.Kind(); {
	case k == offsets.KindBox:
		v.place(t.child(n.Elem()), x.View())
	case pass == PassPlace:
		v.place(t, x.View())
	case x.Arena == nil:
		// A handle of no arena is empty.
	case isText(k) || k == offsets.KindList && t.child(n.Elem()).node().Kind() == offsets.KindU8:
		// One region of bytes shares with none, and may start at 0, as text that passes to wasm does.
		b, end := p.arena.Bytes(), uint64(p.ptr)+uint64(p.n)
		switch {
		case p.n > arena.MaxListBytes:
			v.err = verr("too_large", p.ptr)
			return
		case end > uint64(len(b)) || p.n > 0 && v.from > Reserved && p.ptr < v.from:
			v.err = verr("out_of_bounds", p.ptr)
			return
		case isText(k) && !utf8.Valid(b[p.ptr:end]):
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
	v.buf = p.Arena.Bytes()
	if len(v.buf) < Reserved {
		v.err = verr("out_of_bounds", 0)
		return nil, 0, false
	}
	v.start, v.end = v.a.Len(), v.a.End()
	v.links[0] = t.Linked
	l, ty := t.Linked, t.Index
	if l.nodes.At(ty).IsRef() {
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

// pay pays for the regions claimed, also those of a value that is not valid, and for the claims. It returns the error
// of the validation.
func (v *validator) pay() error {
	steps := (v.size + arena.StepBytes - 1) / arena.StepBytes
	if v.size > 0 {
		steps += (uint64(v.high-v.low) + 1023) / 1024
	}
	if !v.a.Pay(steps) {
		return ErrCostLimit
	}
	return v.err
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
			c := (*[offsets.SizeofNodeCheck]byte)(s.nodes.Mem[f.at:])
			f.at += offsets.SizeofNodeCheck
			ty, off, level = le32(c[offsets.NodeCheckType:]), off+le32(c[offsets.NodeCheckOffset:]), level+uint32(c[offsets.NodeCheckLevels])
			// A string, bool, char or option that is none needs nothing of its node, which may be an
			// import stub.
			switch offsets.Kind(c[offsets.NodeCheckKind]) {
			case offsets.KindString:
				checked, e = true, v.string(off)
			case offsets.KindBool:
				checked, e = true, v.bool(off)
			case offsets.KindChar:
				checked, e = true, v.char(off)
			case offsets.KindOption:
				checked = v.buf[off] == 0
			}
		case stepElems:
			f.at++
		case stepEntries:
			f.at++
			vo, vt := s.nodes.Field(ty, 1)
			e = v.key(s, ty, off, f.i)
			ty, off = vt, off+vo
			checked = s.nodes.At(vt).Plain()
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
		if s.nodes.At(ty).IsRef() {
			s, ty = v.follow(s, ty)
		}
		n := s.nodes.At(ty)
		switch k := n.Kind(); k {
		case offsets.KindBool:
			return frame{}, v.bool(off)
		case offsets.KindChar:
			return frame{}, v.char(off)
		case offsets.KindString, offsets.KindTrusted:
			return frame{}, v.string(off)
		case offsets.KindRecord, offsets.KindTuple:
			return v.frame(s, ty, off, 1, level), nil
		case offsets.KindList, offsets.KindMap:
			if size := n.Len(); k == offsets.KindList && size > 0 {
				return v.frame(s, n.Elem(), off, size, level+1), nil
			}
			return v.items(s, n, v.u32(off), v.u32(off+4), off, level)
		case offsets.KindBox:
			ty = n.Elem()
			en := s.nodes.At(ty)
			ptr := v.u32(off)
			if ptr == 0 {
				return frame{}, verr("null_box", off)
			}
			if e := v.region(ptr, uint64(en.Size()), en.Align()); e != nil {
				return frame{}, e
			}
			off = ptr
		case offsets.KindOption:
			switch v.buf[off] {
			case 0:
				return frame{}, nil
			case 1:
				ty, off = n.Elem(), off+n.Align()
			default:
				return frame{}, verr("bad_discriminant", off)
			}
		case offsets.KindVariant, offsets.KindResult:
			disc := v.load(off, n.DiscSize())
			if disc >= n.CaseCount() {
				return frame{}, verr("bad_discriminant", off)
			}
			payload, ok := s.nodes.Case(ty, disc)
			if !ok {
				return frame{}, nil
			}
			ty, off, level = payload, off+n.Align(), level+1
		case offsets.KindEnum:
			if v.load(off, n.Size()) >= n.Labels() {
				return frame{}, verr("bad_discriminant", off)
			}
			return frame{}, nil
		case offsets.KindFlags:
			if count := n.Labels(); count < 32 && v.load(off, n.Size())>>count != 0 {
				return frame{}, verr("bad_flags", off)
			}
			return frame{}, nil
		default:
			panic("laze: a value of a node of kind " + strconv.Itoa(int(k)))
		}
		// A box's target or a payload, a region root.
		switch n := s.nodes.At(ty); {
		case level+n.Height() > maxDepth:
			return frame{}, verr("depth_limit", off)
		case n.Plain():
			return frame{}, nil
		}
	}
}

// items claims the region at ptr of the count elements or entries of a value of node n of s, a list
// or a map, and returns their parts. The value is in one at level level, and one too large fails
// at off.
func (v *validator) items(s *Linked, n *offsets.Node, ptr, count, off, level uint32) (frame, *ValidateError) {
	ety := n.Elem()
	en := s.nodes.At(ety)
	size := uint64(count) * uint64(en.Size())
	if size > arena.MaxListBytes {
		return frame{}, verr("too_large", off)
	}
	if e := v.region(ptr, size, en.Align()); e != nil {
		return frame{}, e
	}
	return v.elems(s, ety, ptr, count, n.Kind() == offsets.KindMap, level)
}

// elems returns the parts of the n elements from ptr of a list of node ty of s, or with isMap the
// entries of a map whose entry tuple it is, in a value at level level. Their region is claimed.
func (v *validator) elems(s *Linked, ty, ptr, n uint32, isMap bool, level uint32) (frame, *ValidateError) {
	if n == 0 {
		return frame{}, nil
	}
	en := s.nodes.At(ty)
	height := en.Height()
	if isMap {
		// An entry tuple is no level, since its key and value are in the map.
		if level+height > maxDepth {
			vo, _ := s.nodes.Field(ty, 1)
			return frame{}, verr("depth_limit", ptr+vo)
		}
		return frame{k: v.k, ty: ty, off: ptr, n: n, size: en.Size(), end: 1, step: stepEntries, level: uint8(level + 1)}, nil
	}
	if level+1+height > maxDepth {
		return frame{}, verr("depth_limit", ptr)
	}
	return v.frame(s, ty, ptr, n, level+1), nil
}

// frame returns the parts of the n values of node ty of s from off, in a value at level level, or
// none if the values are plain.
func (v *validator) frame(s *Linked, ty, off, n, level uint32) frame {
	if s.nodes.At(ty).IsRef() {
		s, ty = v.follow(s, ty)
	}
	e := s.nodes.At(ty)
	if e.Plain() {
		return frame{}
	}
	f := frame{k: v.k, ty: ty, off: off, n: n, size: e.Size(), end: 1, step: stepElems, level: uint8(level)}
	if k := e.Kind(); k == offsets.KindRecord || k == offsets.KindTuple {
		f.first, f.end = e.Checks()
		f.at = f.first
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
	switch n.Kind() {
	case offsets.KindString:
		e = v.string(off)
	case offsets.KindBool:
		e = v.bool(off)
	case offsets.KindChar:
		e = v.char(off)
	}
	if e != nil {
		return e
	}
	if i > 0 && order.Compare(order.Read(n.Kind(), v.buf, v.buf[off-s.nodes.At(ty).Size():]), order.Read(n.Kind(), v.buf, v.buf[off:])) >= 0 {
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
	if !utf8.Valid(v.buf[ptr : ptr+n]) {
		return verr("bad_utf8", ptr)
	}
	return nil
}

// region checks and claims the bytes a pointer refers to.
func (v *validator) region(off uint32, n uint64, align uint32) *ValidateError {
	switch end := uint64(off) + n; {
	case off&(align-1) != 0:
		return verr("misaligned", off)
	case end > uint64(len(v.buf)):
		return verr("out_of_bounds", off)
	case n == 0:
		return nil
	default:
		if e := v.claim(off, uint32(n)); e != nil {
			return e
		}
		v.size += n
		v.low, v.high = min(v.low, off), max(v.high, uint32(end))
		return nil
	}
}

// full stops the walk with ErrTooLarge.
func (v *validator) full() *ValidateError {
	v.err = ErrTooLarge
	return &errFull
}

var errFull ValidateError

// claim marks the n > 0 bytes at off as used. It fails overlap if any byte already was or is below Reserved, and
// out_of_bounds if one is below from. On overlap the error ends validation, so leaving the conflicting word
// unclaimed doesn't matter.
func (v *validator) claim(off, n uint32) *ValidateError {
	switch {
	case off < Reserved:
		return verr("overlap", off)
	case off < v.from:
		return verr("out_of_bounds", off)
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
