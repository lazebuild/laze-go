package lazecbor

import (
	"encoding/binary"
	"math/bits"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/codec"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/order"
	meta "laze.build/laze/internal/schema"
)

// encoder is one Marshal call's state.
type encoder struct {
	codec.Encoder
	form Form
}

// encode appends the value at v of type t to out in the form form, and returns out as far as it got and
// a failure's code. It sorts in work's free space.
func (e *encoder) encode(t laze.Type, v laze.View, form Form, out []byte, work *arena.Arena) ([]byte, codec.Code) {
	if form != Map && form != Array {
		panic("lazecbor: an encoder given no Form")
	}
	e.form = form
	c := e.run(e.Start(t, v, out, nil, work), v.Offset)
	return e.End(), c
}

func (e *encoder) run(n codec.Node, off uint32) codec.Code {
	if c := e.begin(n, off, e.form); c != 0 {
		return c
	}
	for e.Depth > 0 {
		f := e.Top()
		var c codec.Code
		switch f.Op {
		case codec.EncList:
			c = e.listStep(f)
		case codec.EncTuple:
			c = e.tupleStep(f)
		case codec.EncRecord:
			c = e.recordStep(f)
		case codec.EncMap:
			c = e.mapStep(f)
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

// held gives up the output once it is as much as e holds. It reports false if the writer has failed.
func (e *encoder) held() bool { return len(e.Out) < e.Hold || e.Flush(0) }

// head writes a head of the major type major with the number n.
func (e *encoder) head(major byte, n uint64) {
	out, major := e.Out, major<<5
	switch {
	case n < 24:
		out = append(out, major|byte(n))
	case n <= 0xff:
		out = append(out, major|24, byte(n))
	case n <= 0xffff:
		out = append(out, major|25, byte(n>>8), byte(n))
	case n <= 0xffffffff:
		out = binary.BigEndian.AppendUint32(append(out, major|26), uint32(n))
	default:
		out = binary.BigEndian.AppendUint64(append(out, major|27), n)
	}
	e.Out = out
}

// item writes the value of node n at off, inside another, or its head, opening its frame.
func (e *encoder) item(n codec.Node, off uint32) codec.Code {
	if codec.IsLeaf(n.Kind()) {
		e.leaf(n, off, e.form)
		return 0
	}
	return e.begin(n, off, e.form)
}

// begin writes the value of node n at off, or its head, opening its frame. form is that of the value
// itself. What it contains is in the form of the message. Each turn of the loop but the last goes from a
// variant or result, a level, to its payload.
func (e *encoder) begin(n codec.Node, off uint32, form Form) codec.Code {
	for range codec.MaxDepth + 1 {
		if k := n.Kind(); k == meta.KindOption || k == meta.KindBox {
			var null bool
			var c codec.Code
			n, off, null, c = e.Follow(n, off)
			if c != 0 {
				return c
			}
			if null {
				e.Out = append(e.Out, firstNull)
				return 0
			}
		}
		if k := n.Kind(); k != meta.KindVariant && k != meta.KindResult {
			return e.value(n, off, form)
		}
		if form == Map && n.Tag() != nil {
			return e.tagged(n, off)
		}
		i, floor := e.Disc(n, off), e.T.InUse()
		t := e.T.Case(n, i)
		untagged := n.Untagged()
		switch {
		case untagged:
		case form == Map:
			e.head(majorMap, 1)
			e.text(n.Names().At(i))
		case t.Ty == codec.None:
			e.head(majorUint, uint64(i))
			return 0
		default:
			e.head(majorArray, 2)
			e.head(majorUint, uint64(i))
		}
		if t.Ty == codec.None {
			e.Out = append(e.Out, firstNull)
			return 0
		}
		p, at := e.Deref(t, off+n.PayloadOffset())
		form = e.form
		if untagged {
			form = Map
			if e.T.IsBytes(p) {
				// If another case takes a byte string, this one is an array. The slots may not hold the
				// schemas of both cases at once.
				e.T.Truncate(floor)
				array := e.T.ClassCase(n, codec.ClassBytes) != i
				p, at = e.Deref(e.T.Case(n, i), off+n.PayloadOffset())
				if array {
					return e.leaves(e.T.Elem(p), p, at)
				}
			}
		}
		n, off = p, at
	}
	panic("laze: a value over the depth limit")
}

// value writes a value of n at off that is no variant, or opens it.
func (e *encoder) value(n codec.Node, off uint32, form Form) codec.Code {
	switch k := n.Kind(); k {
	case meta.KindFlags:
		e.flags(n, off, form)
	case meta.KindList:
		if n.Entries() && form == Map {
			return e.openMap(n, off)
		}
		el := e.T.Elem(n)
		ptr, length := e.list(n, off)
		switch k := el.Kind(); {
		case k == meta.KindU8:
			e.string(majorBytes, e.Mem[ptr:ptr+length])
			return 0
		case codec.IsLeaf(k):
			return e.leaves(el, n, off)
		}
		e.open(majorArray, codec.EncFrame{Op: codec.EncList, Ty: n.Ty, Off: ptr, N: length, Aux: el.Ty, Skip: el.Size()}, length)
	case meta.KindMap:
		return e.openMap(n, off)
	case meta.KindRecord:
		f := codec.EncFrame{Op: codec.EncRecord, Ty: n.Ty, Off: off, N: n.FieldCount(), Aux: codec.None, Skip: codec.None, Rest: n.Rest()}
		if form == Map {
			e.open(majorMap, f, e.Members(&f))
			return 0
		}
		f.Op = codec.EncTuple
		f.N = e.present(n, off)
		e.open(majorArray, f, f.N)
	case meta.KindTuple:
		e.open(majorArray, codec.EncFrame{Op: codec.EncTuple, Ty: n.Ty, Off: off, N: n.FieldCount()}, n.FieldCount())
	case meta.Kind(layout.NodeKindTrusted):
		return codec.Unrepresentable
	default:
		e.leaf(n, off, form)
	}
	return 0
}

// list returns the offset of the first element of the list n at off, and its length.
func (e *encoder) list(n codec.Node, off uint32) (uint32, uint32) {
	if length := n.Len(); length != 0 {
		return off, length
	}
	return e.U32(off), e.U32(off + 4)
}

// open writes the head of a container of count items or members, and opens its frame f if it has any.
func (e *encoder) open(major byte, f codec.EncFrame, count uint32) {
	e.head(major, uint64(count))
	if count > 0 {
		e.Open(f)
	}
}

// present returns how many fields the record n at off writes in the array form: all up to the last that
// is not none.
func (e *encoder) present(n codec.Node, off uint32) uint32 {
	floor, count := e.T.InUse(), n.FieldCount()
	for ; count > 0; count-- {
		f := e.T.Field(n, count-1)
		u, at := e.Deref(f.Node, off+f.Offset)
		e.T.Truncate(floor)
		if u.Kind() != meta.KindOption || e.Mem[at] != 0 {
			break
		}
	}
	return count
}

// leaf writes the value of the leaf n at off in the form form, which only an enum has two of.
func (e *encoder) leaf(n codec.Node, off uint32, form Form) {
	switch n.Kind() {
	case meta.KindBool:
		e.Out = append(e.Out, firstFalse|e.Mem[off])
	case meta.KindS8, meta.KindS16, meta.KindS32, meta.KindS64:
		e.int(e.Int(off, n.Size()))
	case meta.KindU8, meta.KindU16, meta.KindU32, meta.KindU64:
		e.head(majorUint, e.Uint(off, n.Size()))
	case meta.KindF32:
		e.Out = binary.BigEndian.AppendUint32(append(e.Out, firstSingle), e.U32(off))
	case meta.KindF64:
		e.Out = binary.BigEndian.AppendUint64(append(e.Out, firstDouble), e.U64(off))
	case meta.KindChar:
		e.rune(rune(e.U32(off)))
	case meta.KindString:
		e.text(e.Str(off))
	case meta.KindEnum:
		i := e.Uint(off, n.Size())
		if form == Map {
			e.text(n.Names().At(uint32(i)))
		} else {
			e.head(majorUint, i)
		}
	default:
		panic("laze: not a leaf")
	}
}

// int writes a signed integer. The number of a negative one is its bits inverted, -1 - x.
func (e *encoder) int(x int64) {
	sign := x >> 63
	e.head(majorNegative&byte(sign), uint64(x^sign))
}

// rune writes the scalar value r as a text.
func (e *encoder) rune(r rune) {
	e.head(majorText, uint64(utf8.RuneLen(r)))
	e.Out = utf8.AppendRune(e.Out, r)
}

func (e *encoder) flags(n codec.Node, off uint32, form Form) {
	set := e.Uint(off, n.Size())
	if form == Array {
		e.head(majorUint, set)
		return
	}
	e.head(majorArray, uint64(bits.OnesCount64(set)))
	for names := n.Names(); set != 0; set &= set - 1 {
		e.text(names.At(uint32(bits.TrailingZeros64(set))))
	}
}

// text writes s, which is UTF-8.
func (e *encoder) text(s []byte) { e.string(majorText, s) }

// string writes the bytes or the text s. A writer is given a long one as it is, after the output.
func (e *encoder) string(major byte, s []byte) {
	if len(s) < 24 {
		e.Out = append(append(e.Out, major<<5|byte(len(s))), s...)
		return
	}
	e.head(major, uint64(len(s)))
	if e.W != nil && len(s) >= codec.PieceAt {
		e.Flush(0)
		e.Give(s)
		return
	}
	e.Out = append(e.Out, s...)
}

// leaves writes the list n of the leaves el at off. It opens no frame.
func (e *encoder) leaves(el, n codec.Node, off uint32) codec.Code {
	ptr, length := e.list(n, off)
	e.head(majorArray, uint64(length))
	size := el.Size()
	for i := uint32(0); i < length; i++ {
		// The run stops where the output's capacity does, and the leaf after it grows that.
		most := min(length-i, codec.PieceAt/size)
		k := e.leafRun(el, e.Mem[ptr+i*size:][:most*size])
		if i += k; i < length {
			e.leaf(el, ptr+i*size, e.form)
		}
		if !e.held() {
			return codec.Refused
		}
	}
	return 0
}

// tagged writes a tagged variant in the map form: a shorthand text when the payload has no member, else
// a map whose first member is the tag, then the payload record's members.
func (e *encoder) tagged(n codec.Node, off uint32) codec.Code {
	name, f, c := e.Tagged(n, off)
	if c != 0 {
		return c
	}
	count := e.Members(&f)
	if count == 0 && n.Shorthand() {
		e.text(name)
		return 0
	}
	e.head(majorMap, uint64(count)+1)
	e.text(n.Tag())
	e.text(name)
	if count > 0 {
		e.Open(f)
	}
	return 0
}

// openMap writes the head of the map or entries list n at off, and opens its frame.
func (e *encoder) openMap(n codec.Node, off uint32) codec.Code {
	el := e.T.Elem(n)
	ptr, length := e.U32(off), e.U32(off+4)
	e.open(majorMap, codec.EncFrame{Op: codec.EncMap, Ty: n.Ty, Off: ptr, N: length, Aux: el.Ty, Skip: el.Size()}, length)
	if n.Kind() == meta.KindList {
		return e.unique(el.Ty, ptr, length, el.Size())
	}
	return 0
}

// unique checks an entries list for a repeated key before any member is written. The key of the entry
// that repeats one is written as the next member's.
func (e *encoder) unique(el, ptr, n, size uint32) codec.Code {
	o, c := e.Repeat(el, ptr, n, size)
	if c == codec.DuplicateKey {
		e.text(e.T.KeyPath(el).Key(e.Mem, e.Mem[o:]).S)
	}
	return c
}

// Each step writes the items of the open container f up to one that opens another, or to its end.

func (e *encoder) listStep(f *codec.EncFrame) codec.Code {
	el := e.Node(f.Aux)
	for depth := e.Depth; e.Depth == depth; {
		if f.I == f.N {
			e.Depth--
			break
		}
		off := f.Off + f.I*f.Skip
		f.I++
		e.Rewalk(f)
		if c := e.begin(el, off, e.form); c != 0 {
			return c
		}
		if !e.held() {
			return codec.Refused
		}
	}
	return 0
}

func (e *encoder) tupleStep(f *codec.EncFrame) codec.Code {
	n := e.Node(f.Ty)
	for depth := e.Depth; e.Depth == depth; {
		if f.I == f.N {
			e.Depth--
			break
		}
		e.Rewalk(f)
		field := e.T.Field(n, f.I)
		f.I++
		if c := e.item(field.Node, f.Off+field.Offset); c != 0 {
			return c
		}
		if !e.held() {
			return codec.Refused
		}
	}
	return 0
}

func (e *encoder) mapStep(f *codec.EncFrame) codec.Code {
	path := e.T.KeyPath(f.Aux)
	for depth := e.Depth; e.Depth == depth; {
		if f.I == f.N {
			e.Depth--
			break
		}
		off := f.Off + f.I*f.Skip
		f.I++
		e.Rewalk(f)
		e.key(path.Key(e.Mem, e.Mem[off:]))
		v, off := e.Value(f.Aux, off)
		if c := e.item(v, off); c != 0 {
			return c
		}
		if !e.held() {
			return codec.Refused
		}
	}
	return 0
}

// key writes the key k of a map.
func (e *encoder) key(k order.Key) {
	switch {
	case k.Kind == order.String:
		e.text(k.S)
	case k.Kind == order.Char:
		e.rune(rune(k.N))
	case k.Kind == order.Bool:
		e.Out = append(e.Out, firstFalse|byte(k.N))
	case k.Kind.Signed():
		e.int(int64(k.N))
	default:
		e.head(majorUint, k.N)
	}
}

// recordStep writes the members of a record in the map form: the fields that are not none, and the
// entries of a rest field.
func (e *encoder) recordStep(f *codec.EncFrame) codec.Code {
	r := e.Node(f.Ty)
	names := r.Names()
	for depth := e.Depth; e.Depth == depth; {
		if f.I == f.N {
			e.Depth--
			break
		}
		i := f.I
		if i == f.Skip {
			f.I++
			continue
		}
		e.Rewalk(f)
		field := e.T.Field(r, i)
		u, at := e.Deref(field.Node, f.Off+field.Offset)
		if i == f.Rest {
			el := e.T.Elem(u)
			ptr, length, size := e.U32(at), e.U32(at+4), el.Size()
			if f.J == length {
				f.I, f.J = i+1, 0
				continue
			}
			if f.J == 0 && u.Kind() == meta.KindList {
				if c := e.unique(el.Ty, ptr, length, size); c != 0 {
					return c
				}
			}
			at = ptr + f.J*size
			f.J++
			k := e.T.KeyPath(el.Ty).Key(e.Mem, e.Mem[at:]).S
			e.text(k)
			if e.Taken(f, k) {
				return codec.DuplicateKey
			}
			u, at = e.Value(el.Ty, at)
		} else {
			f.I++
			if u.Kind() == meta.KindOption && e.Mem[at] == 0 {
				continue
			}
			e.text(names.At(i))
		}
		if c := e.item(u, at); c != 0 {
			return c
		}
		if !e.held() {
			return codec.Refused
		}
	}
	return 0
}
