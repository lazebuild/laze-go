package lazejson

import (
	"bytes"

	"laze.build/laze/internal/codec"
	meta "laze.build/laze/internal/schema"
)

// more reads `,` or the closing byte. It reports whether an item follows, with pos at it.
func (d *decoder) more(close byte) (bool, codec.Fault) {
	c := d.peek()
	if c == close {
		d.Pos++
		return false, codec.Fault{}
	}
	if d.Fr.Count > 0 {
		if c != ',' {
			return false, d.syntax()
		}
		d.Pos++
	}
	d.Fr.Count++
	d.peek()
	return true, codec.Fault{}
}

// member reads the next member's key and `:`, with pos at its value, or the `}`.
func (d *decoder) member() (codec.Text, bool, codec.Fault) {
	more, f := d.more('}')
	if !more || !f.Ok() {
		return codec.Text{}, false, f
	}
	if d.next != '"' {
		return codec.Text{}, false, d.syntax()
	}
	k, f := d.text()
	if !f.Ok() {
		return codec.Text{}, false, f
	}
	if d.peek() != ':' {
		return codec.Text{}, false, d.syntax()
	}
	d.Pos++
	d.peek()
	return k, true, codec.Fault{}
}

func (d *decoder) listStep() codec.Fault {
	more, f := d.more(']')
	if !f.Ok() {
		return f
	}
	if !more {
		return d.CloseList()
	}
	s, f := d.Item()
	if !f.Ok() {
		return f
	}
	return d.begin(d.Node(d.Fr.Aux), s)
}

func (d *decoder) tupleStep() codec.Fault {
	fr := d.Fr
	n := d.Node(fr.Ty)
	fixed := n.Kind() == meta.KindList
	var length uint32
	if fixed {
		length = n.Len()
	} else {
		length = n.FieldCount()
	}
	more, f := d.more(']')
	if !f.Ok() {
		return f
	}
	if !more {
		if fr.Count != length {
			return codec.WrongLength.At(fr.At)
		}
		d.CloseFrame(fr.Base)
		return codec.Fault{}
	}
	i := fr.Count
	if i == length {
		return codec.WrongLength.At(d.Pos)
	}
	d.Level = uint32(fr.Level)
	if fixed {
		return d.begin(d.Node(fr.Aux), fr.Slot().Plus(i*fr.Next))
	}
	field := d.T.Field(n, i)
	return d.begin(field.Node, fr.Slot().Plus(field.Offset))
}

func (d *decoder) flagsStep() codec.Fault {
	more, f := d.more(']')
	if !f.Ok() {
		return f
	}
	if !more {
		d.CloseFrame(d.Fr.Base)
		return codec.Fault{}
	}
	if d.next != '"' {
		return d.mismatch(uint32(d.Fr.Level))
	}
	at := d.Pos
	t, f := d.text()
	if !f.Ok() {
		return f
	}
	return d.Flag(d.Node(d.Fr.Ty), d.Fr.Slot(), t, at)
}

func (d *decoder) casedStep() codec.Fault {
	k, more, f := d.member()
	if !f.Ok() {
		return f
	}
	fr := &d.Fr
	if !more {
		if fr.Count == 0 {
			return codec.WrongLength.At(fr.At)
		}
		d.CloseFrame(fr.Base)
		return codec.Fault{}
	}
	n := d.Node(fr.Ty)
	p, s, f := d.Case(n, k)
	if !f.Ok() {
		return f
	}
	if p.Ty != codec.None {
		return d.begin(p, s)
	}
	if d.next == 'n' {
		return d.lit("null")
	}
	return d.mismatch(d.Level)
}

// tagged opens a tagged variant's object. It finds the tag, reading ahead if it isn't first, writes
// the case, and opens its payload record. If the tag was first, its bit is set and pos is after its
// value. Otherwise pos is after the `{` and the tag member is skipped when met.
func (d *decoder) tagged(n codec.Node, s codec.Slot) codec.Fault {
	at := d.Pos
	d.Look = at
	v, first, f := d.findTag(n.Tag())
	if !f.Ok() {
		return f
	}
	d.Pos = v
	if d.peek() != '"' {
		return d.mismatch(d.Level + 2)
	}
	k, f := d.text()
	if !f.Ok() {
		return f
	}
	d.Look = codec.None
	if !first {
		d.Pos = at + 1
	}
	return d.OpenTagged(n, s, k, v, at, first)
}

// findTag reads ahead in the object at pos for the member tag, skipping the others. It returns the
// offset of its value, and whether it is the first member. Each tagged object is read ahead once.
func (d *decoder) findTag(tag []byte) (uint32, bool, codec.Fault) {
	at := d.Pos
	d.Pos++
	for i := uint32(0); i <= d.Pos; i++ {
		c := d.peek()
		if c == '}' {
			return 0, false, codec.MissingField.At(at)
		}
		if i > 0 {
			if c != ',' {
				return 0, false, d.syntax()
			}
			d.Pos++
		}
		if d.peek() != '"' {
			return 0, false, d.syntax()
		}
		k, f := d.text()
		if !f.Ok() {
			return 0, false, f
		}
		hit := bytes.Equal(d.Bytes(k), tag)
		d.Drop(k)
		if d.peek() != ':' {
			return 0, false, d.syntax()
		}
		d.Pos++
		d.peek()
		if hit {
			return d.Pos, i == 0, codec.Fault{}
		}
		if f := d.skip(d.Level + 2); !f.Ok() {
			return 0, false, f
		}
	}
	panic("laze: read-ahead read no member")
}

// recordStep decodes one member of a record or tagged payload: the tag, a field by prediction
// or by names, else a rest entry.
func (d *decoder) recordStep() codec.Fault {
	k, more, f := d.member()
	if !f.Ok() {
		return f
	}
	if !more {
		return d.CloseRecord()
	}
	fr := &d.Fr
	if fr.Op == codec.OpTagged && bytes.Equal(d.Bytes(k), d.Node(fr.Aux).Tag()) {
		d.Drop(k)
		d.SeeTag()
		return d.skip(uint32(fr.Level))
	}
	if fr.Ty == codec.None {
		return codec.UnknownKey.At(d.Pos)
	}
	r := d.Node(fr.Ty)
	// Encoders write fields in order, so a key is first compared with the name of the next one.
	i, ok := fr.Next, r.IsField(fr.Next, d.Bytes(k))
	if !ok {
		i, ok = r.Find(d.Bytes(k))
	}
	if !ok {
		v, s, f := d.RestMember(r, k, d.Pos)
		if !f.Ok() {
			return f
		}
		return d.begin(v, s)
	}
	d.Drop(k)
	field, s := d.Member(r, i)
	return d.begin(field, s)
}

// mapStep decodes the next member of a map or entries list.
func (d *decoder) mapStep() codec.Fault {
	k, more, f := d.member()
	if !f.Ok() {
		return f
	}
	if !more {
		return d.CloseMap()
	}
	key, f := d.keyValue(k)
	if !f.Ok() {
		return f
	}
	d.Drop(k)
	v, s, f := d.Entry(key)
	if !f.Ok() {
		return f
	}
	return d.begin(v, s)
}

// keyValue returns a member key as the inline bits of the key of the open map's entry, at the member's
// value.
func (d *decoder) keyValue(k codec.Text) (uint64, codec.Fault) {
	b, kind := d.Bytes(k), d.T.KeyPath(d.Fr.Aux).Kind
	var code codec.Code
	switch kind {
	case meta.KindString:
		return d.ArenaStr(k, d.Pos)
	case meta.KindChar:
		if r, ok := codec.Rune(b); ok {
			return r, codec.Fault{}
		}
		code = codec.BadKey
	case meta.KindBool:
		switch string(b) {
		case "true":
			return 1, codec.Fault{}
		case "false":
			return 0, codec.Fault{}
		}
		code = codec.BadKey
	default:
		neg, mag, c := decimal(b)
		if c == 0 {
			x, ok := intBits(kind, neg, mag)
			if ok {
				return x, codec.Fault{}
			}
			c = codec.OutOfRange
		}
		code = c
		if c == codec.Syntax {
			code = codec.BadKey
		}
	}
	return 0, code.At(d.Pos)
}
