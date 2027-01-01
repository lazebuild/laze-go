package lazejson

import (
	"bytes"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
)

func (d *Decoder) listStep(more bool) fault {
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
func (d *Decoder) closeList() fault {
	fr := d.fr
	n, size, align := fr.count, fr.next, d.node(fr.aux).Align()
	if d.a.End() != fr.base-n*size {
		panic("laze: list staging out of step")
	}
	p, ok := d.a.CopyDown(fr.base, n, size, align)
	if !ok {
		return fault{codeTooLarge, d.at(fr.at)}
	}
	d.meter.regions += uint64(n) * uint64(size)
	d.put(fr.off, uint64(p)|uint64(n)<<32, 8)
	d.close(fr.base)
	return fault{}
}

func (d *Decoder) tupleStep(more bool) fault {
	fr := d.fr
	n := d.node(fr.ty)
	fixed := n.Kind() == offsets.KindList
	var length uint32
	if fixed {
		length = n.Len()
	} else {
		length = n.FieldCount()
	}
	if !more {
		if fr.count != length {
			return fault{codeWrongLength, fr.at}
		}
		d.close(fr.base)
		return fault{}
	}
	i := fr.count - 1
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

func (d *Decoder) flagsStep(more bool) fault {
	fr := d.fr
	switch {
	case !more:
		d.close(fr.base)
		return fault{}
	case d.peek() != '"':
		return d.mismatch(uint32(fr.level))
	}
	return d.quote(d.node(fr.ty), fr.off)
}

func (d *Decoder) casedStep(k text, more bool) fault {
	fr := d.fr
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

// tagStep reads the first member of a tagged variant's object, whose key is its tag. An object that starts with
// another member, or has none, fails missing_field once it is read to its end, as skipped JSON is.
func (d *Decoder) tagStep(k text, more bool) fault {
	fr := d.fr
	if !more {
		return fault{codeMissingField, fr.at}
	}
	hit := bytes.Equal(k.b, d.node(fr.ty).tag())
	d.drop(k)
	switch {
	case !hit:
		d.skip = skipping{on: true, depth: 1, objects: 1, open: uint32(fr.level), then: fault{codeMissingField, fr.at}}
		d.phase = phValue
		return fault{}
	case d.peek() != '"':
		return d.mismatch(uint32(fr.level) + 1)
	}
	return d.quote(d.node(fr.ty), fr.off)
}

// tagged makes the frame of a tagged variant's object that of its payload record, once its tag k is read, whose
// value is at v. It writes the case. The object's members are in the payload record, two levels below what holds
// the variant, with or without a payload. A tag that names no case is the tag field of the fallback's record.
func (d *Decoder) tagged(k text, v uint32) fault {
	fr := d.fr
	n := d.node(fr.ty)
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
	d.put(fr.off, uint64(i), n.DiscSize())
	rt, rs, fields := none, fr.off, uint32(0)
	var e fault
	if p := d.t.caseTy(n, i); p != none {
		if rt, rs, e = d.unbox(p, fr.off+n.Payload(), fr.at); !e.Ok() {
			return e
		}
		if uint32(fr.level)+d.node(rt).Height() > maxDepth {
			return fault{codeDepthLimit, fr.at}
		}
		fields = d.node(rt).FieldCount()
	}
	o := opTagged
	if !named {
		o = opRecord
	}
	d.fr = frame{op: o, floor: uint8(d.t.n), level: fr.level + 1, ty: rt, off: rs, at: fr.at, count: 1, aux: fr.ty}
	if d.fr.base, e = d.push((fields+7)/8, fr.at); !e.Ok() || named {
		return e
	}
	bit, _ := d.node(rt).find(n.tag())
	d.seen(bit)
	d.fr.next = bit + 1
	f := d.t.field(d.node(rt), bit)
	_, fs, e := d.unbox(f.ty, rs+f.offset, fr.at)
	if e.Ok() {
		d.put(fs, tag, 8)
	}
	return e
}

// shorthand decodes a shorthand string as that case with an empty payload record.
func (d *Decoder) shorthand(n node, s uint32, k text, at uint32) fault {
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

// recordMember decodes one member of a record or tagged payload: a field by prediction or by names,
// else a rest entry. A member that repeats the tag, which came first, or a field is noted in dup for
// the close to report. A repeated field's bytes are zeroed first, so its value decodes as the
// first did.
func (d *Decoder) recordMember(k text) fault {
	fr := d.fr
	if fr.op == opTagged && bytes.Equal(k.b, d.node(fr.aux).tag()) {
		d.drop(k)
		if fr.dup == 0 {
			d.fr.dup = d.here()
		}
		d.skip = skipping{on: true, open: uint32(fr.level)}
		d.phase = phValue
		return fault{}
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
func (d *Decoder) restMember(r node, k text) fault {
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
func (d *Decoder) mapStep(k text, more bool) fault {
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
func (d *Decoder) keyValue(e uint32, k text) (uint64, fault) {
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
func (d *Decoder) entry(e uint32, s uint32, key uint64) fault {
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
