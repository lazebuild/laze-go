package lazecbor

import (
	"io"
	"math"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/codec"
	meta "laze.build/laze/internal/schema"
)

// decoder is one Unmarshal call's state.
type decoder struct {
	codec.Decoder
	past [codec.MaxDepth]past // what the item that skip reads past has open, reused unzeroed
}

// decode decodes in as a value of t into a, returning the offset of its inline part. On failure a's
// values are as they were.
func (d *decoder) decode(t laze.Type, in []byte, a *laze.Arena) (uint32, codec.Fault) {
	ty, s, f := d.Start(t, in, a)
	if f.Ok() {
		f = d.run(ty, s)
	}
	return s.Off, d.End(f)
}

// decodeFrom decodes what r reads as decode does it in memory, through a window in work. It returns
// r's error if that ended it.
func (d *decoder) decodeFrom(t laze.Type, r io.Reader, work *arena.Arena, a *laze.Arena) (uint32, codec.Fault, error) {
	in := d.Open(r, work)
	defer d.Close()
	off, f := d.decode(t, in, a)
	return off, f, d.Err()
}

func (d *decoder) run(ty uint32, s codec.Slot) codec.Fault {
	if f := d.item(d.Node(ty), s); !f.Ok() {
		return f
	}
	// Each step opens or closes a container, whose head is a byte or more.
	for steps := uint64(0); d.Depth > 0; steps++ {
		if steps > 2*uint64(d.Pos) {
			panic("laze: more steps than containers")
		}
		if f := d.step(); !f.Ok() {
			return f
		}
	}
	if len(d.From(d.Pos)) > 0 || d.Fill(d.Pos) {
		return codec.Syntax.At(d.Pos)
	}
	return codec.Fault{}
}

func (d *decoder) step() codec.Fault {
	switch d.Fr.Op {
	case codec.OpList:
		return d.listStep()
	case codec.OpTuple:
		return d.tupleStep()
	case codec.OpRecord, codec.OpTagged:
		return d.recordStep()
	case codec.OpMap, codec.OpEntries:
		return d.mapStep()
	case codec.OpCased:
		return d.casedStep()
	}
	return d.indexedStep()
}

// item decodes the next item as a value of n into s. A scalar, and a list of them, is decoded whole. Any
// other container is decoded up to its first item that is a container, opening its frame.
func (d *decoder) item(n codec.Node, s codec.Slot) codec.Fault {
	h, f := d.head()
	if !f.Ok() {
		return f
	}
	if !codec.IsLeaf(n.Kind()) {
		n, s, f = d.reach(n, s, h)
		if !f.Ok() || n.Ty == codec.None {
			return f
		}
		if !codec.IsLeaf(n.Kind()) {
			return d.container(n, s, h)
		}
	}
	return d.leaf(n, s, h)
}

// reach follows n at s, whose item is h, to what the item is a value of, as Follow does.
func (d *decoder) reach(n codec.Node, s codec.Slot, h head) (codec.Node, codec.Slot, codec.Fault) {
	if d.Level+n.Height() > codec.MaxDepth {
		return n, s, codec.DepthLimit.At(h.at)
	}
	if n.Follows() {
		return d.Follow(n, s, h.class(), h.at)
	}
	return n, s, codec.Fault{}
}

// leaf decodes the item h as the leaf n into s, whose bytes are zero, or those of a repeated member.
func (d *decoder) leaf(n codec.Node, s codec.Slot, h head) codec.Fault {
	var x uint64
	var c codec.Code
	switch k := n.Kind(); k {
	case meta.KindString:
		p, size, f := d.string(h)
		if !f.Ok() {
			return f
		}
		x = codec.Pair(p, size, 1)
	case meta.KindF32, meta.KindF64:
		x, c = floatBits(k, h)
	case meta.KindBool:
		if h.first&^1 != firstFalse {
			c = codec.WrongType
		}
		x = uint64(h.first & 1)
	case meta.KindEnum:
		if h.major() != majorUint {
			t, f := d.name(h)
			if !f.Ok() {
				return f
			}
			return d.Enum(n, s, t, h.at)
		}
		if x = h.n; x >= uint64(n.Names().Len()) {
			c = codec.UnknownCase
		}
	case meta.KindChar:
		t, f := d.name(h)
		if !f.Ok() {
			return f
		}
		return d.Char(s, t, h.at)
	default:
		x, c = intBits(k, h)
	}
	if c != 0 {
		return c.At(h.at)
	}
	d.Put(s, x, n.Size())
	return codec.Fault{}
}

// name reads the item h, which a kind takes only as a text string.
func (d *decoder) name(h head) (codec.Text, codec.Fault) {
	if h.major() != majorText {
		return codec.Text{}, codec.WrongType.At(h.at)
	}
	return d.text(h)
}

// intBits returns the little-endian bits of the item h as an integer of kind k. A float is one if its
// value is.
func intBits(k meta.Kind, h head) (uint64, codec.Code) {
	negative, n := h.major() == majorNegative, h.n
	if h.major() > majorNegative {
		x, ok := float(h)
		if !ok || x != math.Trunc(x) || math.IsInf(x, 0) {
			return 0, codec.WrongType
		}
		if math.Abs(x) >= 1<<64 {
			return 0, codec.OutOfRange
		}
		negative, n = x < 0, uint64(math.Abs(x))
		if negative {
			n--
		}
	}
	x, ok := codec.IntBits(k, negative, n)
	if !ok {
		return 0, codec.OutOfRange
	}
	return x, 0
}

// float returns the value of the float h, or reports that h is no float.
func float(h head) (float64, bool) {
	switch h.first {
	case firstDouble:
		return math.Float64frombits(h.n), true
	case firstSingle:
		return float64(math.Float32frombits(uint32(h.n))), true
	case firstHalf:
		exp, frac := int(h.n>>10&31), float64(h.n&1023)
		x := math.Ldexp(1024+frac, exp-25)
		switch {
		case exp == 0:
			x = math.Ldexp(frac, -24)
		case exp == 31 && frac == 0:
			x = math.Inf(1)
		case exp == 31:
			x = math.NaN()
		}
		if h.n>>15 == 1 {
			x = -x
		}
		return x, true
	}
	return 0, false
}

// floatBits returns the bits of the item h as a float of kind k. Those of a float of k's width are kept
// as they are, and another number is rounded once, from its exact value.
func floatBits(k meta.Kind, h head) (uint64, codec.Code) {
	if k == meta.KindF64 && h.first == firstDouble || k == meta.KindF32 && h.first == firstSingle {
		return h.n, 0
	}
	x, ok := float(h)
	switch {
	case h.major() == majorUint:
		if k == meta.KindF32 {
			return uint64(math.Float32bits(float32(h.n))), 0
		}
		return math.Float64bits(float64(h.n)), 0
	case h.major() == majorNegative && h.n == math.MaxUint64:
		// The one integer whose magnitude, 2^64, is no uint64.
		x = -(1 << 64)
	case h.major() == majorNegative:
		if k == meta.KindF32 {
			return uint64(math.Float32bits(-float32(h.n + 1))), 0
		}
		return math.Float64bits(-float64(h.n + 1)), 0
	case !ok:
		return 0, codec.WrongType
	}
	switch {
	case k == meta.KindF64 && math.IsNaN(x):
		return codec.NaN, 0
	case k == meta.KindF64:
		return math.Float64bits(x), 0
	case math.IsNaN(x):
		return codec.NaN32, 0
	}
	y := float32(x)
	if math.IsInf(float64(y), 0) && !math.IsInf(x, 0) {
		return 0, codec.OutOfRange
	}
	return uint64(math.Float32bits(y)), 0
}

// container decodes the item h as a value of n, which holds others, into s.
func (d *decoder) container(n codec.Node, s codec.Slot, h head) codec.Fault {
	major := h.major()
	switch k := n.Kind(); {
	case k == meta.KindRecord && major == majorArray, k == meta.KindTuple && major == majorArray:
		return d.fields(n, s, h)
	case k == meta.KindRecord && major == majorMap:
		f := d.OpenRecord(n, s, h.at)
		d.expect(h)
		return f
	case k == meta.KindList && major == majorBytes && d.T.IsBytes(n):
		return d.bytes(n, s, h)
	case k == meta.KindList && major == majorArray:
		return d.list(n, s, h)
	case k == meta.KindMap && major == majorMap, k == meta.KindList && major == majorMap && n.Entries():
		op := codec.OpMap
		if k == meta.KindList {
			op = codec.OpEntries
		}
		e := d.T.Elem(n)
		d.open(op, n, s, e.Ty, e.Size(), h)
		return codec.Fault{}
	case k == meta.KindFlags:
		return d.flags(n, s, h)
	case k == meta.KindVariant && major == majorMap && n.Tag() != nil:
		return d.tagged(n, s, h)
	case k == meta.KindVariant && major == majorText && n.Shorthand():
		t, f := d.text(h)
		if !f.Ok() {
			return f
		}
		return d.Shorthand(n, s, t, h.at)
	case k == meta.KindVariant || k == meta.KindResult:
		switch major {
		case majorMap:
			d.open(codec.OpCased, n, s, 0, 0, h)
			return codec.Fault{}
		case majorUint, majorArray:
			return d.indexed(n, s, h)
		}
	}
	return codec.WrongType.At(h.at)
}

// open makes the container of the head h the frame.
func (d *decoder) open(op codec.Op, n codec.Node, s codec.Slot, aux, next uint32, h head) {
	d.OpenFrame(op, n.Ty, s, aux, next, h.at)
	d.expect(h)
}

// expect sets how many items or members the frame has to those that its head h gives.
func (d *decoder) expect(h head) { d.Fr.Left, d.Fr.Endless = h.count(), h.endless() }

// string decodes the text string h to the end of the arena's values, returning its offset and length.
// One that is whole in the window is compared with the room that is left, checked and copied once.
func (d *decoder) string(h head) (uint32, uint32, codec.Fault) {
	if h.major() != majorText {
		return 0, 0, codec.WrongType.At(h.at)
	}
	b := d.From(d.Pos)
	if h.n > uint64(len(b)) {
		p := d.A.Len()
		f := d.gather(h)
		return p, d.A.Len() - p, f
	}
	n := uint32(h.n)
	b = b[:n]
	p, ok := d.A.Reserve(n, 1)
	if !ok {
		return 0, 0, codec.TooLarge.At(h.at)
	}
	if !codec.ValidUTF8(b) {
		return 0, 0, codec.BadUTF8.At(h.at)
	}
	copy(d.A.Buf()[p:p+n], b)
	d.A.SetLen(p + n)
	d.Pos += n
	return p, n, codec.Fault{}
}

// gather copies the contents of the string h, bytes or text, to the end of the arena's values.
func (d *decoder) gather(h head) codec.Fault {
	if !h.endless() {
		return d.take(h, h.at)
	}
	for total := uint64(0); ; {
		c, more, f := d.chunk(h, &total)
		if !f.Ok() || !more {
			return f
		}
		if f := d.take(c, h.at); !f.Ok() {
			return f
		}
	}
}

// chunk reads the head of the next chunk of the endless string h, whose chunks so far have total bytes.
// It reports false at the string's end.
func (d *decoder) chunk(h head, total *uint64) (head, bool, codec.Fault) {
	end, f := d.ended()
	if end {
		return head{}, false, codec.Fault{}
	}
	var c head
	if f.Ok() {
		c, f = d.head()
	}
	if !f.Ok() || c.major() != h.major() || c.endless() {
		return head{}, false, codec.Syntax.At(h.at)
	}
	if c.n > arena.MaxListBytes-*total {
		return head{}, false, codec.TooLarge.At(h.at)
	}
	*total += c.n
	return c, true, codec.Fault{}
}

// take copies the contents of c, the string at at or a chunk of it, to the end of the arena's values, as
// much at a time as the window has.
func (d *decoder) take(c head, at uint32) codec.Fault {
	if c.n > arena.MaxListBytes || c.n > d.A.FreeMax() {
		return codec.TooLarge.At(at)
	}
	start := d.A.Len()
	for left := uint32(c.n); left > 0; {
		b := d.From(d.Pos)
		if len(b) == 0 {
			if !d.Fill(d.Pos) {
				return codec.Syntax.At(at)
			}
			continue
		}
		n := min(uint32(len(b)), left)
		p, ok := d.A.Reserve(n, 1)
		if !ok {
			panic("laze: no room for a string that the arena has room for")
		}
		copy(d.A.Buf()[p:p+n], b)
		d.A.SetLen(p + n)
		d.Pos += n
		left -= n
	}
	if c.major() == majorText && !codec.ValidUTF8(d.A.Bytes()[start:]) {
		return codec.BadUTF8.At(at)
	}
	return codec.Fault{}
}

// fit reads the contents of c, the string at at or a chunk of it, into the window, and checks them.
func (d *decoder) fit(c head, at uint32) codec.Fault {
	if c.n > arena.MaxListBytes {
		return codec.TooLarge.At(at)
	}
	for uint64(len(d.From(d.Pos))) < c.n {
		if !d.Fill(d.Pos) {
			return codec.Syntax.At(at)
		}
	}
	if c.major() == majorText && !codec.ValidUTF8(d.From(d.Pos)[:c.n]) {
		return codec.BadUTF8.At(at)
	}
	return codec.Fault{}
}

// text reads the text string h, a name or a key, in place, or on the arena's top if it is in chunks.
func (d *decoder) text(h head) (codec.Text, codec.Fault) {
	if !h.endless() {
		if f := d.fit(h, h.at); !f.Ok() {
			return codec.Text{}, f
		}
		t := codec.Text{Start: d.Pos, N: uint32(h.n)}
		d.Pos += t.N
		return t, codec.Fault{}
	}
	p := d.A.Len()
	if f := d.gather(h); !f.Ok() {
		return codec.Text{}, f
	}
	n, pop := d.A.Len()-p, d.A.TopLen()
	w, f := d.Push(n, h.at)
	if !f.Ok() {
		return codec.Text{}, f
	}
	copy(d.A.TopAt(w), d.A.Bytes()[p:])
	d.A.SetLen(p)
	return codec.Text{Top: true, Start: w, N: n, Pop: pop}, codec.Fault{}
}

// bytes decodes the byte string h as the list n of u8 at s.
func (d *decoder) bytes(n codec.Node, s codec.Slot, h head) codec.Fault {
	p := d.A.Len()
	if f := d.gather(h); !f.Ok() {
		return f
	}
	return d.PutBytes(n, s, p, h.at)
}

// flags decodes the item h, the bits of the flags n or an array of their names, into s.
func (d *decoder) flags(n codec.Node, s codec.Slot, h head) codec.Fault {
	switch h.major() {
	case majorUint:
		if h.n>>n.Names().Len() != 0 {
			return codec.UnknownCase.At(h.at)
		}
		d.Put(s, h.n, n.Size())
		return codec.Fault{}
	case majorArray:
		clear(d.Mem(s)[:n.Size()])
		for {
			more, f := d.next(&h)
			if !f.Ok() || !more {
				return f
			}
			x, f := d.head()
			if !f.Ok() {
				return f
			}
			t, f := d.name(x)
			if !f.Ok() {
				return f
			}
			if f := d.Flag(n, s, t, x.at); !f.Ok() {
				return f
			}
		}
	}
	return codec.WrongType.At(h.at)
}

// indexed decodes the item h as the variant or result n into s: a case's index, or an array of the
// index and the payload, which is then the frame.
func (d *decoder) indexed(n codec.Node, s codec.Slot, h head) codec.Fault {
	d.open(codec.OpIndexed, n, s, 0, 0, h)
	x := h
	if h.major() == majorArray {
		more, f := d.more()
		if !f.Ok() {
			return f
		}
		if !more {
			return codec.WrongLength.At(h.at)
		}
		if x, f = d.head(); !f.Ok() {
			return f
		}
		if x.major() != majorUint {
			return codec.WrongType.At(x.at)
		}
	}
	if x.n >= uint64(n.Names().Len()) {
		return codec.UnknownCase.At(x.at)
	}
	p, ps := d.SetCase(n, uint32(x.n))
	if (p.Ty == codec.None) != (h.major() == majorUint) {
		return codec.WrongType.At(h.at)
	}
	if p.Ty == codec.None {
		d.CloseFrame(d.Fr.Base)
		return codec.Fault{}
	}
	more, f := d.more()
	if !f.Ok() {
		return f
	}
	if !more {
		return codec.WrongLength.At(h.at)
	}
	return d.item(p, ps)
}
