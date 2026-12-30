package lazejson

import (
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/order"
)

func (d *decoder) closeMap() fault {
	fr := d.fr
	pair, e := d.gather(fr.aux, fr.count, fr.op == opEntries)
	if !e.Ok() {
		return e
	}
	d.put(fr.off, pair, 8)
	d.close(fr.base)
	return fault{}
}

// gather checks the n entries of type e staged from the frame's base for a repeated key, and copies them
// into one allocation, in key order, or with keep in input order. It returns the list or map's inline bits.
func (d *decoder) gather(e, n uint32, keep bool) (uint64, fault) {
	fr := &d.fr
	size, align := d.node(e).Size(), d.node(e).Align()
	if d.a.End() != fr.base-n*(size+4) {
		panic("laze: entry staging out of step")
	}
	perm, err := d.push(4*n, fr.at)
	if !err.Ok() {
		return 0, err
	}
	words := d.buf[perm : perm+4*n]
	for i := range n {
		order.SetWord(words, i, fr.base-(i+1)*(size+4))
	}
	if err := d.arrange(perm, n, e, keep); !err.Ok() {
		return 0, err
	}
	if uint64(n)*uint64(size) > arena.MaxListBytes {
		return 0, fault{codeTooLarge, fr.at}
	}
	p, ok := d.a.Gather(perm, n, size, align)
	if !ok {
		return 0, fault{codeTooLarge, d.at(fr.at)}
	}
	return uint64(p) | uint64(n)<<32, fault{}
}

// arrange checks the staged entries of type e at the offsets in the n words at perm for a repeated key.
// Ascending keys, the common case, take one pass. Otherwise the words are sorted by (key, offset), in
// place for a map, or in a copy when keep keeps input order. A later entry has a lower offset, so the
// order is total.
func (d *decoder) arrange(perm, n, e uint32, keep bool) fault {
	path := d.t.keyPath(e)
	keyOf := func(w uint32) key { return path.key(d.buf, d.buf[w:]) }
	words := d.buf[perm : perm+4*n]
	ascending := true
	for i := uint32(1); i < n && ascending; i++ {
		ascending = order.Compare(keyOf(order.Word(words, i-1)), keyOf(order.Word(words, i))) < 0
	}
	if ascending {
		return fault{}
	}
	sorted := perm
	if keep {
		s, err := d.push(4*n, d.fr.at)
		if !err.Ok() {
			return err
		}
		copy(d.buf[s:], words)
		sorted = s
	}
	words = d.buf[sorted : sorted+4*n]
	order.Sort(words, func(a, b uint32) bool {
		c := order.Compare(keyOf(a), keyOf(b))
		return c < 0 || c == 0 && a > b
	})
	if w, ok := firstRepeat(words, keyOf, func(a, b uint32) bool { return a > b }); ok {
		return fault{codeDuplicateKey, le32(d.buf[w+d.node(e).Size():])}
	}
	d.a.SetEnd(perm)
	return fault{}
}

// closeRecord finishes the rest field, which reports the first repeated key, or else reports a
// repeated field. Then it visits only the unseen fields, a byte of the seen bitset at a time.
func (d *decoder) closeRecord() fault {
	fr := d.fr
	bits := fr.base
	n, ri := uint32(0), none
	if fr.ty != none {
		r := d.node(fr.ty)
		n, ri = r.FieldCount(), r.rest()
		if fr.op == opTagged && d.buf[bits+n/8]>>(n%8)&1 == 0 {
			panic("laze: tag not seen")
		}
	}
	switch {
	case ri != none:
		d.seen(ri)
		if e := d.finishRest(d.t.field(d.node(fr.ty), ri)); !e.Ok() {
			return e
		}
	case fr.dup != 0:
		return fault{codeDuplicateKey, fr.dup}
	}
	for i := uint32(0); i < n; {
		b := d.buf[bits+i/8]
		if i%8 == 0 && b == 0xff {
			i += 8
			continue
		}
		if b>>(i%8)&1 == 0 {
			d.t.truncate(uint32(fr.floor))
			if e := d.absent(d.node(fr.ty), i); !e.Ok() {
				return e
			}
		}
		i++
	}
	d.close(fr.base + fr.bitsetLen(n))
	if fr.kept {
		// The stack goes on from before what the look ahead kept.
		d.a.SetEnd(le32(d.buf[d.a.End():]))
	}
	return fault{}
}

// absent finishes field i, which had no member. An option is none, and anything else is missing.
func (d *decoder) absent(r node, i uint32) fault {
	fr := d.fr
	f := d.t.field(r, i)
	if d.node(d.t.unboxed(f.ty)).Kind() != offsets.KindOption {
		return fault{codeMissingField, fr.at}
	}
	_, s, e := d.unbox(f.ty, fr.off+f.offset, fr.at)
	if e.Ok() && d.buf[s] != 0 {
		panic("laze: unseen option not zero")
	}
	return e
}

// finishRest gathers the staged entries of the rest field as a map or entries list, and writes the field.
// It reports the first member that repeats a key, a field's or an entry's.
func (d *decoder) finishRest(f field) fault {
	fr := d.fr
	u := d.node(d.t.unboxed(f.ty))
	e := d.t.elem(u)
	top := d.a.End()
	pair, err := d.gather(e, (fr.base-top)/(d.node(e).Size()+4), u.Kind() == offsets.KindList)
	switch {
	case fr.dup != 0 && err.Code == codeDuplicateKey:
		return fault{codeDuplicateKey, min(err.Offset, fr.dup)}
	case !err.Ok():
		return err
	case fr.dup != 0:
		return fault{codeDuplicateKey, fr.dup}
	}
	_, s, err := d.unbox(f.ty, fr.off+f.offset, fr.at)
	if !err.Ok() {
		return err
	}
	d.put(s, pair, 8)
	d.a.SetEnd(top)
	return fault{}
}
