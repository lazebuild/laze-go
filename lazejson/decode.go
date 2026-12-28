package lazejson

import (
	"io"
	"math"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/codec"
	"laze.build/laze/internal/jsonnum"
	meta "laze.build/laze/internal/schema"
)

// decoder is one Unmarshal call's state.
type decoder struct {
	codec.Decoder
	next byte // what peek returned last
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
	d.peek()
	if f := d.begin(d.Node(ty), s); !f.Ok() {
		return f
	}
	for steps := uint32(0); d.Depth > 0; steps++ {
		if steps > d.Pos {
			panic("laze: a step read no token")
		}
		d.T.Truncate(uint32(d.Fr.Floor))
		if f := d.step(); !f.Ok() {
			return f
		}
	}
	if d.peek(); len(d.From(d.Pos)) > 0 {
		return d.syntax()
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
	return d.flagsStep()
}

// begin decodes the value at pos, which the caller has peeked, as a value of n into s, whose bytes are zero,
// or those of a repeated member. It decodes a scalar whole, or a container up to its `[` or `{`,
// opening its frame. It fails depth_limit first if the value, or a payload it reaches, has a height that
// takes it past level codec.MaxDepth.
func (d *decoder) begin(n codec.Node, s codec.Slot) codec.Fault {
	if d.Level+n.Height() > codec.MaxDepth {
		return codec.DepthLimit.At(d.Pos)
	}
	if n.Follows() {
		var f codec.Fault
		n, s, f = d.Follow(n, s, classOf(d.next), d.Pos)
		switch {
		case f.Code == codec.WrongType:
			return d.mismatch(d.Level)
		case !f.Ok():
			return f
		case n.Ty == codec.None:
			return d.lit("null")
		}
	}
	return d.value(n, s, d.next)
}

// classOf returns the class of the value that starts with c.
func classOf(c byte) codec.Class {
	switch c {
	case 'n':
		return codec.ClassNull
	case 't', 'f':
		return codec.ClassBool
	case '"':
		return codec.ClassString
	case '[':
		return codec.ClassArray
	case '{':
		return codec.ClassObject
	}
	if startsNumber(c) {
		return codec.ClassNumber
	}
	return codec.ClassNone
}

func (d *decoder) value(n codec.Node, s codec.Slot, c byte) codec.Fault {
	switch k := n.Kind(); {
	case k == meta.KindBool && c == 't':
		f := d.lit("true")
		if f.Ok() {
			d.Put(s, 1, 1)
		}
		return f
	case k == meta.KindBool && c == 'f':
		return d.lit("false")
	case k == meta.KindF32 || k == meta.KindF64:
		return d.float(n, s, c)
	case isInt(k):
		return d.int(n, s, c)
	case c == '"' && k == meta.KindString:
		return d.string(s)
	case c == '"' && (k == meta.KindChar || k == meta.KindEnum || k == meta.KindVariant && n.Shorthand()):
		return d.name(n, s)
	case c == '{' && k == meta.KindVariant && n.Tag() != nil:
		return d.tagged(n, s)
	case c == '{' && (k == meta.KindVariant || k == meta.KindResult):
		return d.open(codec.OpCased, n, s, 0, 0)
	case c == '{' && k == meta.KindRecord:
		f := d.OpenRecord(n, s, d.Pos)
		d.Pos++
		return f
	case c == '"' && k == meta.KindList && n.HasBase64():
		return d.base64(n, s)
	case c == '{' && k == meta.KindMap, c == '{' && k == meta.KindList && n.Entries():
		o := codec.OpMap
		if k == meta.KindList {
			o = codec.OpEntries
		}
		e := d.T.Elem(n)
		return d.open(o, n, s, e.Ty, e.Size())
	case c == '[' && k == meta.KindList && !(n.Entries() || n.HasBase64()):
		o := codec.OpList
		if n.Len() != 0 {
			o = codec.OpTuple
		}
		e := d.T.Elem(n)
		return d.open(o, n, s, e.Ty, e.Size())
	case c == '[' && k == meta.KindTuple:
		return d.open(codec.OpTuple, n, s, 0, 0)
	case c == '[' && k == meta.KindFlags:
		clear(d.Mem(s)[:n.Size()])
		return d.open(codec.OpFlags, n, s, 0, 0)
	}
	return d.mismatch(d.Level)
}

// open reads the `[` or `{` at pos and makes it the frame.
func (d *decoder) open(o codec.Op, n codec.Node, s codec.Slot, aux, next uint32) codec.Fault {
	d.OpenFrame(o, n.Ty, s, aux, next, d.Pos)
	d.Pos++
	return codec.Fault{}
}

func (d *decoder) int(n codec.Node, s codec.Slot, c byte) codec.Fault {
	k := n.Kind()
	at := d.Pos
	var neg bool
	var mag uint64
	var code codec.Code
	switch {
	case c == '"' && (k == meta.KindS64 || k == meta.KindU64):
		t, f := d.text()
		if !f.Ok() {
			return f
		}
		neg, mag, code = decimal(d.Bytes(t))
		d.Drop(t)
		if code == codec.Syntax {
			code = codec.WrongType
		}
	case startsNumber(c):
		x, integer, f := d.number()
		if !f.Ok() {
			return f
		}
		if !integer {
			return codec.WrongType.At(at)
		}
		if neg = x[0] == '-'; neg {
			x = x[1:]
		}
		mag, code = magnitude(x)
	default:
		return d.mismatch(d.Level)
	}
	if code != 0 {
		return code.At(at)
	}
	x, ok := intBits(k, neg, mag)
	if !ok {
		return codec.OutOfRange.At(at)
	}
	d.Put(s, x, n.Size())
	return codec.Fault{}
}

func (d *decoder) float(n codec.Node, s codec.Slot, c byte) codec.Fault {
	bits := 64
	if n.Kind() == meta.KindF32 {
		bits = 32
	}
	var x float64
	at := d.Pos
	switch {
	case c == '"':
		t, f := d.text()
		if !f.Ok() {
			return f
		}
		switch b := d.Bytes(t); string(b) {
		case "NaN":
			x = math.Float64frombits(codec.NaN)
		case "Infinity":
			x = math.Inf(1)
		case "-Infinity":
			x = math.Inf(-1)
		default:
			d.Drop(t)
			return codec.WrongType.At(at)
		}
		d.Drop(t)
	case startsNumber(c):
		text, _, f := d.number()
		if !f.Ok() {
			return f
		}
		x = jsonnum.ParseFloat(text, bits)
		if math.IsInf(x, 0) {
			return codec.OutOfRange.At(at)
		}
	default:
		return d.mismatch(d.Level)
	}
	switch {
	case bits == 32 && math.IsNaN(x):
		d.Put(s, codec.NaN32, 4)
	case bits == 32:
		d.Put(s, uint64(math.Float32bits(float32(x))), 4)
	default:
		d.Put(s, math.Float64bits(x), 8)
	}
	return codec.Fault{}
}

// name decodes a string as a char, an enum's case, or a variant's as a shorthand.
func (d *decoder) name(n codec.Node, s codec.Slot) codec.Fault {
	at := d.Pos
	t, f := d.text()
	if !f.Ok() {
		return f
	}
	switch n.Kind() {
	case meta.KindChar:
		return d.Char(s, t, at)
	case meta.KindEnum:
		return d.Enum(n, s, t, at)
	}
	return d.Shorthand(n, s, t, at)
}

func (d *decoder) string(s codec.Slot) codec.Fault {
	p, n, f := d.arenaString()
	if !f.Ok() {
		return f
	}
	d.Put(s, codec.Pair(p, n, 1), 8)
	return codec.Fault{}
}

// base64 decodes a base64 list's string. The string is unescaped onto the arena's values as a
// string is, then decoded in place there. A fixed-length list's bytes then move to its slot.
func (d *decoder) base64(n codec.Node, s codec.Slot) codec.Fault {
	at := d.Pos
	p, size, f := d.arenaString()
	if !f.Ok() {
		return f
	}
	buf := d.A.Buf()
	alphabet, _ := n.Base64()
	m, ok := decodeBase64(buf[p:p+size], alphabet)
	if !ok {
		return codec.BadBase64.At(at)
	}
	d.A.SetLen(p + m)
	return d.PutBytes(n, s, p, at)
}

// arenaString unescapes a string straight onto the arena's values, returning its offset and
// length. Nothing else allocates while it's open. Without escapes its body is copied. With escapes
// its raw length is reserved, which unescaping never exceeds, so the closing quote is found first.
func (d *decoder) arenaString() (uint32, uint32, codec.Fault) {
	at := d.Pos
	body := d.From(at + 1)
	plain, ascii := plainRun(body)
	run := uint32(plain)
	var p, n uint32
	if run < uint32(len(body)) && body[run] == '"' && (ascii || codec.ValidUTF8(body[:run])) {
		var ok bool
		if p, ok = d.A.Reserve(run, 1); !ok {
			return 0, 0, codec.TooLarge.At(at)
		}
		copy(d.A.Buf()[p:p+run], body[:run])
		d.A.SetLen(p + run)
		d.Pos, n = at+run+2, run
	} else {
		end, ok := d.stringEnd(at, at+1+run)
		if !ok {
			_, _, f := d.unquote(at, nil, arena.MaxListBytes)
			if f.Ok() {
				panic("laze: an unterminated string read")
			}
			return 0, 0, f
		}
		var f codec.Fault
		if p, n, f = d.escaped(at, end); !f.Ok() {
			return 0, 0, f
		}
	}
	return p, n, codec.Fault{}
}

// escaped unescapes the string at at, whose closing quote is at end, onto the arena's values. When
// the arena can't reserve its raw length, the unescaped length is measured and reserved, so
// escapes never need more room than the value. A syntax error in it is still reported first.
func (d *decoder) escaped(at, end uint32) (uint32, uint32, codec.Fault) {
	room := end - at - 1
	start, ok := d.A.Reserve(room, 1)
	if !ok {
		_, n, f := d.unquote(at, nil, arena.MaxListBytes)
		if f.Code == codec.Syntax {
			return 0, 0, f
		}
		if start, ok = d.A.Reserve(n, 1); !ok {
			return 0, 0, codec.TooLarge.At(at)
		}
		room = n
	}
	next, n, f := d.unquote(at, d.A.Buf()[start:start+room], arena.MaxListBytes)
	if !f.Ok() {
		return 0, 0, f
	}
	d.A.SetLen(start + n)
	d.Pos = next
	return start, n, codec.Fault{}
}
