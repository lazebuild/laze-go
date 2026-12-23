package lazejson

import (
	"bytes"
	"unicode/utf8"

	"laze.build/laze/internal/arena"

	meta "laze.build/laze/internal/schema"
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
func (d *decoder) member() (text, bool, fault) {
	more, e := d.more('}')
	if !more || !e.Ok() {
		return text{}, false, e
	}
	if d.next != '"' {
		return text{}, false, d.syntax()
	}
	k, e := d.text()
	if !e.Ok() {
		return text{}, false, e
	}
	if d.peek() != ':' {
		return text{}, false, d.syntax()
	}
	d.pos++
	d.peek()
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
		return fault{codeTooLarge, d.pos}
	}
	w, e := d.push(fr.next, none)
	if !e.Ok() {
		return e
	}
	if w != fr.base+fr.count*fr.next {
		panic("laze: list staging out of step")
	}
	d.level = uint32(fr.level)
	return d.begin(fr.aux, slot{spaceTop, w})
}

// closeList copies the staged elements, at their final size, into one allocation. The top grows
// down, so they are staged last first.
func (d *decoder) closeList() fault {
	fr := d.fr
	n, size, align := fr.count, fr.next, d.node(fr.aux).align()
	if d.a.TopLen() != fr.base+n*size {
		panic("laze: list staging out of step")
	}
	p, ok := d.a.CopyDown(fr.base, n, size, align)
	if !ok {
		return fault{codeTooLarge, d.at(fr.at)}
	}
	d.put(fr.slot(), uint64(p)|uint64(n)<<32, 8)
	d.close(fr.base)
	return fault{}
}

func (d *decoder) tupleStep() fault {
	fr := d.fr
	n := d.node(fr.ty)
	fixed := n.kind() == meta.KindList
	var length uint32
	if fixed {
		length = n.len()
	} else {
		length = n.fieldCount()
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
		return fault{codeWrongLength, d.pos}
	}
	d.level = uint32(fr.level)
	if fixed {
		return d.begin(fr.aux, fr.slot().plus(i*fr.next))
	}
	f := d.t.field(n, i)
	return d.begin(f.ty, fr.slot().plus(f.offset))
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
	if d.next != '"' {
		return d.mismatch(uint32(fr.level))
	}
	at := d.pos
	t, e := d.text()
	if !e.Ok() {
		return e
	}
	bit, ok := d.node(fr.ty).find(d.bytes(t))
	d.drop(t)
	if !ok {
		return fault{codeUnknownCase, at}
	}
	if d.testAndSet(fr.slot(), bit) {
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
		if bytes.Equal(d.bytes(k), n.name(fr.aux)) {
			return fault{codeDuplicateKey, d.pos}
		}
		return fault{codeWrongLength, d.pos}
	}
	i, ok := n.find(d.bytes(k))
	d.drop(k)
	if !ok {
		return fault{codeUnknownCase, d.pos}
	}
	d.fr.next, d.fr.aux = 1, i
	d.put(fr.slot(), uint64(i), n.discSize())
	d.level = uint32(fr.level)
	if p := d.t.caseTy(n, i); p != none {
		return d.begin(p, fr.slot().plus(n.payloadOffset()))
	}
	if d.next == 'n' {
		return d.lit("null")
	}
	return d.mismatch(d.level)
}

// tagged opens a tagged variant's object. It finds the tag, reading ahead if it isn't first, writes
// the case, and opens its payload record. If the tag was first, its bit is set and pos is after its
// value. Otherwise pos is after the `{` and the tag member is skipped when met. The object's
// members are in the payload record, two levels below what holds the variant, with or without a
// payload.
func (d *decoder) tagged(t uint32, s slot) fault {
	at := d.pos
	n := d.node(t)
	d.look = at
	v, first, e := d.findTag(n.tag())
	if !e.Ok() {
		return e
	}
	d.pos = v
	if d.peek() != '"' {
		return d.mismatch(d.level + 2)
	}
	k, e := d.text()
	if !e.Ok() {
		return e
	}
	after := d.pos
	d.look = none
	i, named := n.find(d.bytes(k))
	fallback := !named
	if fallback {
		if i = n.fallback(); i == none {
			return fault{codeUnknownCase, v}
		}
	}
	var tagText uint64
	if fallback && first {
		if tagText, e = d.arenaStr(k, v); !e.Ok() {
			return e
		}
	}
	d.drop(k)
	d.put(s, uint64(i), n.discSize())
	if e := d.openTagged(n, t, s, i, fallback, at); !e.Ok() || !first {
		return e
	}
	return d.tagFirst(n, fallback, tagText, after)
}

// openTagged opens the payload record of case i of the tagged variant n, whose `{` is at at.
func (d *decoder) openTagged(n node, t uint32, s slot, i uint32, fallback bool, at uint32) fault {
	rt, rs := none, s
	if p := d.t.caseTy(n, i); p != none {
		var e fault
		if rt, rs, e = d.unbox(p, s.plus(n.payloadOffset()), at); !e.Ok() {
			return e
		}
		if d.level+1+d.node(rt).height() > maxDepth {
			return fault{codeDepthLimit, at}
		}
	}
	o := opTagged
	if fallback {
		o = opRecord
	}
	d.pos = at + 1
	d.openAt(o, rt, rs, t, 0, at)
	d.fr.level++
	fields := uint32(0)
	if rt != none {
		fields = d.node(rt).fieldCount()
	}
	w, e := d.push(d.fr.bitsetLen(fields), at)
	d.fr.base = w
	return e
}

// tagFirst marks the tag, the payload's first member, as read. It sets its bit, the fallback's tag
// field, and pos after its value.
func (d *decoder) tagFirst(n node, fallback bool, tagText uint64, after uint32) fault {
	fr := d.fr
	bit := uint32(0)
	if fr.ty != none {
		bit = d.node(fr.ty).fieldCount()
	}
	if fallback {
		bit, _ = d.node(fr.ty).find(n.tag())
	}
	d.seen(bit)
	d.fr.count, d.fr.next, d.pos = 1, bit+1, after
	if !fallback {
		return fault{}
	}
	f := d.t.field(d.node(fr.ty), bit)
	_, fs, e := d.unbox(f.ty, fr.slot().plus(f.offset), fr.at)
	if e.Ok() {
		d.put(fs, tagText, 8)
	}
	return e
}

// findTag reads ahead in the object at pos for the member tag, skipping the others. It returns the
// offset of its value, and whether it is the first member. pos is left at the `{`. Each tagged
// object is read ahead once.
func (d *decoder) findTag(tag []byte) (uint32, bool, fault) {
	at := d.pos
	d.pos++
	for i := uint32(0); i <= d.pos; i++ {
		c := d.peek()
		if c == '}' {
			return 0, false, fault{codeMissingField, at}
		}
		if i > 0 {
			if c != ',' {
				return 0, false, d.syntax()
			}
			d.pos++
		}
		if d.peek() != '"' {
			return 0, false, d.syntax()
		}
		k, e := d.text()
		if !e.Ok() {
			return 0, false, e
		}
		hit := bytes.Equal(d.bytes(k), tag)
		d.drop(k)
		if d.peek() != ':' {
			return 0, false, d.syntax()
		}
		d.pos++
		d.peek()
		if hit {
			v := d.pos
			d.pos = at
			return v, i == 0, fault{}
		}
		if e := d.skip(d.level + 2); !e.Ok() {
			return 0, false, e
		}
	}
	panic("laze: read-ahead read no member")
}

// shorthand decodes a shorthand string as that case with an empty payload record.
func (d *decoder) shorthand(n node, s slot) fault {
	at := d.pos
	k, e := d.text()
	if !e.Ok() {
		return e
	}
	i, named := n.find(d.bytes(k))
	var tag uint64
	if !named {
		if n.fallback() == none {
			return fault{codeUnknownCase, at}
		}
		if tag, e = d.arenaStr(k, at); !e.Ok() {
			return e
		}
		i = n.fallback()
	}
	d.drop(k)
	d.put(s, uint64(i), n.discSize())
	p := d.t.caseTy(n, i)
	if p == none {
		return fault{}
	}
	r, rs, e := d.unbox(p, s.plus(n.payloadOffset()), at)
	if !e.Ok() {
		return e
	}
	rn := d.node(r)
	if d.level+1+rn.height() > maxDepth {
		return fault{codeDepthLimit, at}
	}
	floor, rest := d.t.n, rn.rest()
	for i := range rn.fieldCount() {
		d.t.truncate(floor)
		f := d.t.field(rn, i)
		u := d.node(d.t.unboxed(f.ty))
		var x uint64
		switch {
		case i == rest:
			x = uint64(d.node(d.t.elem(u)).align())
		case !named && bytes.Equal(rn.name(i), n.tag()):
			x = tag
		case u.kind() != meta.KindOption:
			return fault{codeMissingField, at}
		}
		_, fs, e := d.unbox(f.ty, rs.plus(f.offset), at)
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

// recordMember decodes one member of a record or tagged payload: the tag, a field by prediction
// or by names, else a rest entry. A member that repeats the tag or a field is noted in dup for
// the close to report. A repeated field's bytes are zeroed first, so its value decodes as the
// first did.
func (d *decoder) recordMember(k text) fault {
	fr := d.fr
	fields := uint32(0)
	if fr.ty != none {
		fields = d.node(fr.ty).fieldCount()
	}
	if fr.op == opTagged && bytes.Equal(d.bytes(k), d.node(fr.aux).tag()) {
		d.drop(k)
		if d.seen(fields) && fr.dup == 0 {
			d.fr.dup = d.pos
		}
		return d.skip(uint32(fr.level))
	}
	if fr.ty == none {
		return fault{codeUnknownKey, d.pos}
	}
	r := d.node(fr.ty)
	i, ok := r.fieldNamed(fr.next, d.bytes(k))
	if !ok {
		return d.restMember(r, k)
	}
	d.drop(k)
	f := d.t.field(r, i)
	s := fr.slot().plus(f.offset)
	if d.seen(i) {
		if fr.dup == 0 {
			d.fr.dup = d.pos
		}
		clear(d.mem(s)[:d.node(f.ty).size()])
	}
	d.fr.next = i + 1
	d.level = uint32(fr.level)
	return d.begin(f.ty, s)
}

// restMember stages a member no field's JSON name takes as an entry of the rest field, then a
// header, the position of its value. The header follows the entry, so a walk from the frame's base
// meets it first.
func (d *decoder) restMember(r node, k text) fault {
	ri := r.rest()
	if ri == none {
		return fault{codeUnknownKey, d.pos}
	}
	rest := d.t.field(r, ri).ty
	e := d.t.elem(d.node(d.t.unboxed(rest)))
	key, err := d.keyValue(e, k)
	if !err.Ok() {
		return err
	}
	// The rest field, a map or entries list, is a level below the record.
	d.level = uint32(d.fr.level) + 1
	d.drop(k)
	size := d.node(e).size()
	w, err := d.push(size+4, none)
	if !err.Ok() {
		return err
	}
	d.put(slot{spaceTop, w}.plus(size), uint64(d.pos), 4)
	return d.entry(e, slot{spaceTop, w}, key)
}

// mapStep stages the next entry, then the position of its value, which a repeated key is reported at.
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
		return fault{codeTooLarge, d.pos}
	}
	key, e := d.keyValue(fr.aux, k)
	if !e.Ok() {
		return e
	}
	d.drop(k)
	w, e := d.push(fr.next+4, none)
	if !e.Ok() {
		return e
	}
	if w != fr.base+fr.count*(fr.next+4) {
		panic("laze: map staging out of step")
	}
	d.put(slot{spaceTop, w}.plus(fr.next), uint64(d.pos), 4)
	d.level = uint32(fr.level)
	return d.entry(fr.aux, slot{spaceTop, w}, key)
}

// keyValue returns a member key as the inline bits of the key of entry type e, at the member's
// value.
func (d *decoder) keyValue(e uint32, k text) (uint64, fault) {
	b, kind := d.bytes(k), d.t.keyPath(e).kind
	var code code
	switch kind {
	case meta.KindString:
		return d.arenaStr(k, none)
	case meta.KindChar:
		if r, size := utf8.DecodeRune(b); len(b) > 0 && size == len(b) {
			return uint64(r), fault{}
		}
		code = codeBadKey
	case meta.KindBool:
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
	return 0, fault{code, d.pos}
}

// entry writes an entry of type e at s: its key's bits, then the member's value. An entries list's
// element is a record, a level. A map's entry tuple is not.
func (d *decoder) entry(e uint32, s slot, key uint64) fault {
	r, rs, err := d.unbox(e, s, none)
	if !err.Ok() {
		return err
	}
	rn := d.node(r)
	if rn.kind() == meta.KindRecord {
		d.level++
	}
	floor, kf := d.t.n, d.t.field(rn, 0)
	kt, ks, err := d.unbox(kf.ty, rs.plus(kf.offset), none)
	if !err.Ok() {
		return err
	}
	d.put(ks, key, d.node(kt).size())
	d.t.truncate(floor)
	vf := d.t.field(rn, 1)
	return d.begin(vf.ty, rs.plus(vf.offset))
}
