package lazejson

import (
	"bytes"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
)

// more reads `,` or the closing byte. It reports whether an item follows, with pos at it.
func (d *decoder) more(close byte) (bool, fault) {
	c := d.peek()
	if c == close {
		d.pos++
		return false, fault{}
	}
	if d.fr.count > 0 {
		if c != ',' {
			return false, d.syntax()
		}
		d.pos++
	}
	d.fr.count++
	d.peek()
	return true, fault{}
}

// member reads the next member's key and `:`, with pos at its value, or the `}`.
func (d *decoder) member() (k text, more bool, e fault) {
	if more, e = d.more('}'); !more || !e.Ok() {
		return text{}, false, e
	}
	if d.peek() != '"' {
		return text{}, false, d.syntax()
	}
	if d.key, e = d.text(); !e.Ok() {
		return text{}, false, e
	}
	if d.peek() != ':' {
		return text{}, false, d.syntax()
	}
	d.pos++
	d.peek()
	k, d.key = d.key, text{}
	return k, true, fault{}
}

func (d *decoder) listStep() fault {
	more, e := d.more(']')
	if !e.Ok() {
		return e
	}
	if !more {
		return d.closeList()
	}
	fr := d.fr
	if uint64(fr.count)*uint64(fr.next) > arena.MaxListBytes {
		return fault{codeTooLarge, d.here()}
	}
	w, e := d.push(fr.next, none)
	if !e.Ok() {
		return e
	}
	if w != fr.base-fr.count*fr.next {
		panic("laze: list staging out of step")
	}
	d.level = uint32(fr.level)
	return d.begin(fr.aux, w)
}

// closeList copies the staged elements, at their final size, into one allocation. The stack grows
// down, so they are staged last first.
func (d *decoder) closeList() fault {
	fr := d.fr
	n, size, align := fr.count, fr.next, d.node(fr.aux).Align()
	if d.a.End() != fr.base-n*size {
		panic("laze: list staging out of step")
	}
	p, ok := d.a.CopyDown(fr.base, n, size, align)
	if !ok {
		return fault{codeTooLarge, d.at(fr.at)}
	}
	d.put(fr.off, uint64(p)|uint64(n)<<32, 8)
	d.close(fr.base)
	return fault{}
}

func (d *decoder) tupleStep() fault {
	fr := d.fr
	n := d.node(fr.ty)
	fixed := n.Kind() == offsets.KindList
	var length uint32
	if fixed {
		length = n.Len()
	} else {
		length = n.FieldCount()
	}
	more, e := d.more(']')
	if !e.Ok() {
		return e
	}
	if !more {
		if fr.count != length {
			return fault{codeWrongLength, fr.at}
		}
		d.close(fr.base)
		return fault{}
	}
	i := fr.count
	if i == length {
		return fault{codeWrongLength, d.here()}
	}
	d.level = uint32(fr.level)
	if fixed {
		return d.begin(fr.aux, fr.off+i*fr.next)
	}
	f := d.t.field(n, i)
	return d.begin(f.ty, fr.off+f.offset)
}

func (d *decoder) flagsStep() fault {
	more, e := d.more(']')
	if !e.Ok() {
		return e
	}
	if !more {
		d.close(d.fr.base)
		return fault{}
	}
	fr := d.fr
	if d.peek() != '"' {
		return d.mismatch(uint32(fr.level))
	}
	at := d.here()
	t, e := d.text()
	if !e.Ok() {
		return e
	}
	bit, ok := d.node(fr.ty).find(t.b)
	if !ok {
		return fault{codeUnknownCase, at}
	}
	d.drop(t)
	if d.testAndSet(fr.off, bit) {
		return fault{codeDuplicateFlag, at}
	}
	return fault{}
}

func (d *decoder) casedStep() fault {
	fr := d.fr
	k, more, e := d.member()
	if !e.Ok() {
		return e
	}
	if !more {
		if fr.next == 0 {
			return fault{codeWrongLength, fr.at}
		}
		d.close(fr.base)
		return fault{}
	}
	n := d.node(fr.ty)
	if fr.next == 1 {
		if bytes.Equal(k.b, n.name(fr.aux)) {
			return fault{codeDuplicateKey, d.here()}
		}
		return fault{codeWrongLength, d.here()}
	}
	i, ok := n.find(k.b)
	if !ok {
		return fault{codeUnknownCase, d.here()}
	}
	d.drop(k)
	d.fr.next, d.fr.aux = 1, i
	d.put(fr.off, uint64(i), n.DiscSize())
	d.level = uint32(fr.level)
	if p := d.t.caseTy(n, i); p != none {
		return d.begin(p, fr.off+n.Payload())
	}
	if d.peek() == 'n' {
		return d.lit("null")
	}
	return d.mismatch(d.level)
}

// tagged opens a tagged variant's object, whose first member is its tag. It writes the case and opens its
// payload record, with pos after the tag's value. The object's members are in the payload record, two levels
// below what holds the variant, with or without a payload. A tag that names no case is the tag field of the
// fallback's record.
func (d *decoder) tagged(t uint32, s uint32) fault {
	at := d.here()
	n := d.node(t)
	if e := d.tagKey(n.tag()); !e.Ok() {
		return e
	}
	if d.peek() != '"' {
		return d.mismatch(d.level + 2)
	}
	v := d.here()
	k, e := d.text()
	if !e.Ok() {
		return e
	}
	i, named := n.find(k.b)
	var tag uint64
	if named {
		d.drop(k)
	} else {
		if i = n.fallback(); i == none {
			return fault{codeUnknownCase, v}
		}
		tag = d.place(k)
	}
	d.put(s, uint64(i), n.DiscSize())
	rt, rs, fields := none, s, uint32(0)
	if p := d.t.caseTy(n, i); p != none {
		if rt, rs, e = d.unbox(p, s+n.Payload(), at); !e.Ok() {
			return e
		}
		if d.level+1+d.node(rt).Height() > maxDepth {
			return fault{codeDepthLimit, at}
		}
		fields = d.node(rt).FieldCount()
	}
	o := opTagged
	if !named {
		o = opRecord
	}
	if e := d.openAt(o, rt, rs, t, 0, at); !e.Ok() {
		return e
	}
	d.fr.level++
	d.fr.count = 1
	if d.fr.base, e = d.push((fields+7)/8, at); !e.Ok() || named {
		return e
	}
	bit, _ := d.node(rt).find(n.tag())
	d.seen(bit)
	d.fr.next = bit + 1
	f := d.t.field(d.node(rt), bit)
	_, fs, e := d.unbox(f.ty, rs+f.offset, at)
	if e.Ok() {
		d.put(fs, tag, 8)
	}
	return e
}

// tagKey reads the `{` at pos, the key tag and its `:`, and leaves pos at the tag's value. An object that starts
// with another member, or has none, fails missing_field once it is read to its end, as skipped JSON is.
func (d *decoder) tagKey(tag []byte) fault {
	at := d.here()
	d.pos++
	switch d.peek() {
	case '}':
		return fault{codeMissingField, at}
	case '"':
	default:
		return d.syntax()
	}
	k, e := d.text()
	if !e.Ok() {
		return e
	}
	hit := bytes.Equal(k.b, tag)
	d.drop(k)
	if d.peek() != ':' {
		return d.syntax()
	}
	d.pos++
	d.peek()
	if hit {
		return fault{}
	}
	depth, objects := uint32(1), uint64(1)
	for i := uint32(0); depth > 0; i++ {
		if i > d.here() {
			panic("laze: a member read no byte")
		}
		if e = d.skip(d.level + 2); !e.Ok() {
			return e
		}
		if depth, objects, e = d.skipAfter(depth, objects); !e.Ok() {
			return e
		}
	}
	return fault{codeMissingField, at}
}

// shorthand decodes a shorthand string as that case with an empty payload record.
func (d *decoder) shorthand(n node, s uint32) fault {
	at := d.here()
	k, e := d.text()
	if !e.Ok() {
		return e
	}
	i, named := n.find(k.b)
	var tag uint64
	if !named {
		if n.fallback() == none {
			return fault{codeUnknownCase, at}
		}
		tag, i = d.place(k), n.fallback()
	} else {
		d.drop(k)
	}
	d.put(s, uint64(i), n.DiscSize())
	p := d.t.caseTy(n, i)
	if p == none {
		return fault{}
	}
	r, rs, e := d.unbox(p, s+n.Payload(), at)
	if !e.Ok() {
		return e
	}
	rn := d.node(r)
	if d.level+1+rn.Height() > maxDepth {
		return fault{codeDepthLimit, at}
	}
	floor, rest := d.t.n, rn.rest()
	for i := range rn.FieldCount() {
		d.t.truncate(floor)
		f := d.t.field(rn, i)
		u := d.node(d.t.unboxed(f.ty))
		var x uint64
		switch {
		case i == rest:
			x = uint64(d.node(d.t.elem(u)).Align())
		case !named && bytes.Equal(rn.name(i), n.tag()):
			x = tag
		case u.Kind() != offsets.KindOption:
			return fault{codeMissingField, at}
		}
		_, fs, e := d.unbox(f.ty, rs+f.offset, at)
		if !e.Ok() {
			return e
		}
		if x != 0 {
			d.put(fs, x, 8)
		}
	}
	return fault{}
}

func (d *decoder) recordStep() fault {
	k, more, e := d.member()
	if !e.Ok() {
		return e
	}
	if !more {
		return d.closeRecord()
	}
	return d.recordMember(k)
}

// recordMember decodes one member of a record or tagged payload: a field by prediction or by names,
// else a rest entry. A member that repeats the tag, which came first, or a field is noted in dup for
// the close to report. A repeated field's bytes are zeroed first, so its value decodes as the
// first did.
func (d *decoder) recordMember(k text) fault {
	fr := d.fr
	if fr.op == opTagged && bytes.Equal(k.b, d.node(fr.aux).tag()) {
		d.drop(k)
		if fr.dup == 0 {
			d.fr.dup = d.here()
		}
		return d.skip(uint32(fr.level))
	}
	if fr.ty == none {
		return fault{codeUnknownKey, d.here()}
	}
	r := d.node(fr.ty)
	i, ok := r.fieldNamed(fr.next, k.b)
	if !ok {
		return d.restMember(r, k)
	}
	d.drop(k)
	f := d.t.field(r, i)
	s := fr.off + f.offset
	if d.seen(i) {
		if fr.dup == 0 {
			d.fr.dup = d.here()
		}
		clear(d.buf[s : s+d.node(f.ty).Size()])
	}
	d.fr.next = i + 1
	d.level = uint32(fr.level)
	return d.begin(f.ty, s)
}

// restMember stages a member no field's JSON name takes as an entry of the rest field, then a
// header, the offset of its value. The header follows the entry, so a walk from the frame's base
// meets it first.
func (d *decoder) restMember(r node, k text) fault {
	ri := r.rest()
	if ri == none {
		return fault{codeUnknownKey, d.here()}
	}
	rest := d.t.field(r, ri).ty
	e := d.t.elem(d.node(d.t.unboxed(rest)))
	key, err := d.keyValue(e, k)
	if !err.Ok() {
		return err
	}
	// The rest field, a map or entries list, is a level below the record.
	d.level = uint32(d.fr.level) + 1
	size := d.node(e).Size()
	w, err := d.push(size+4, none)
	if !err.Ok() {
		return err
	}
	d.put(w+size, uint64(d.here()), 4)
	return d.entry(e, w, key)
}

// mapStep stages the next entry, then the offset of its value, which a repeated key is reported at.
func (d *decoder) mapStep() fault {
	k, more, e := d.member()
	if !e.Ok() {
		return e
	}
	if !more {
		return d.closeMap()
	}
	fr := d.fr
	if uint64(fr.count)*uint64(fr.next) > arena.MaxListBytes {
		return fault{codeTooLarge, d.here()}
	}
	key, e := d.keyValue(fr.aux, k)
	if !e.Ok() {
		return e
	}
	w, e := d.push(fr.next+4, none)
	if !e.Ok() {
		return e
	}
	if w != fr.base-fr.count*(fr.next+4) {
		panic("laze: map staging out of step")
	}
	d.put(w+fr.next, uint64(d.here()), 4)
	d.level = uint32(fr.level)
	return d.entry(fr.aux, w, key)
}

// keyValue returns member key k as the inline bits of the key of entry type e, at the member's value. k is
// placed or dropped.
func (d *decoder) keyValue(e uint32, k text) (uint64, fault) {
	b, kind := k.b, d.t.keyPath(e).kind
	if kind == offsets.KindString {
		return d.place(k), fault{}
	}
	d.drop(k)
	var code code
	switch kind {
	case offsets.KindChar:
		if r, size := utf8.DecodeRune(b); len(b) > 0 && size == len(b) {
			return uint64(r), fault{}
		}
		code = codeBadKey
	case offsets.KindBool:
		switch string(b) {
		case "true":
			return 1, fault{}
		case "false":
			return 0, fault{}
		}
		code = codeBadKey
	default:
		neg, mag, c := decimal(b)
		if c == 0 {
			x, ok := intBits(kind, neg, mag)
			if ok {
				return x, fault{}
			}
			c = codeOutOfRange
		}
		code = c
		if c == codeSyntax {
			code = codeBadKey
		}
	}
	return 0, fault{code, d.here()}
}

// entry writes an entry of type e at s: its key's bits, then the member's value. An entries list's
// element is a record, a level. A map's entry tuple is not.
func (d *decoder) entry(e uint32, s uint32, key uint64) fault {
	r, rs, err := d.unbox(e, s, none)
	if !err.Ok() {
		return err
	}
	rn := d.node(r)
	if rn.Kind() == offsets.KindRecord {
		d.level++
	}
	floor, kf := d.t.n, d.t.field(rn, 0)
	kt, ks, err := d.unbox(kf.ty, rs+kf.offset, none)
	if !err.Ok() {
		return err
	}
	d.put(ks, key, d.node(kt).Size())
	d.t.truncate(floor)
	vf := d.t.field(rn, 1)
	return d.begin(vf.ty, rs+vf.offset)
}
