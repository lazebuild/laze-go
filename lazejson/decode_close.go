package lazejson

import (
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/order"

	meta "laze.build/laze/internal/schema"
)

func (d *decoder) closeMap() fault {
	fr := d.fr
	n := fr.count
	if d.a.TopLen() != fr.base+n*(fr.next+4) {
		panic("laze: map staging out of step")
	}
	perm, e := d.push(4*n, fr.at)
	if !e.Ok() {
		return e
	}
	words := d.a.TopAt(perm)[:4*n]
	for i := range n {
		order.SetWord(words, i, fr.base+(i+1)*(fr.next+4))
	}
	if e := d.arrange(perm, n, fr.aux, fr.op == opEntries); !e.Ok() {
		return e
	}
	pair, e := d.copyEntries(perm, n, fr.aux, fr.at)
	if !e.Ok() {
		return e
	}
	d.put(fr.slot(), pair, 8)
	d.close(fr.base)
	return fault{}
}

// arrange checks the staged entries of type e at the distances in the n words at perm for a
// repeated key. Ascending keys, the common case, take one pass. Otherwise the words are sorted by
// (key, distance), in place for a map, or in a copy when keep keeps input order. Distances grow
// in input order, so the order is total.
func (d *decoder) arrange(perm, n, e uint32, keep bool) fault {
	path := d.t.keyPath(e)
	keyOf := func(w uint32) key { return path.key(d.a.Bytes(), d.a.TopAt(w)) }
	words := d.a.TopAt(perm)[:4*n]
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
		copy(d.a.TopAt(s)[:4*n], d.a.TopAt(perm)[:4*n])
		sorted = s
	}
	words = d.a.TopAt(sorted)[:4*n]
	order.Sort(words, func(a, b uint32) bool {
		c := order.Compare(keyOf(a), keyOf(b))
		return c < 0 || c == 0 && a < b
	})
	if w, ok := firstRepeat(words, keyOf); ok {
		return fault{codeDuplicateKey, le32(d.mem(slot{spaceTop, w}.plus(d.node(e).size())))}
	}
	d.a.TruncateTop(perm)
	return fault{}
}

// copyEntries copies the entries of type e at the distances in the n words at perm, in that
// order, into one allocation, returning the list or map's inline bits.
func (d *decoder) copyEntries(perm, n, e, at uint32) (uint64, fault) {
	size, align := d.node(e).size(), d.node(e).align()
	if uint64(n)*uint64(size) > arena.MaxListBytes {
		return 0, fault{codeTooLarge, at}
	}
	p, ok := d.a.Gather(perm, n, size, align)
	if !ok {
		return 0, fault{codeTooLarge, d.at(at)}
	}
	return uint64(p) | uint64(n)<<32, fault{}
}

// closeRecord finishes the rest field, which reports the first repeated key, or else reports a
// repeated field. Then it visits only the unseen fields, a byte of the seen bitset at a time.
func (d *decoder) closeRecord() fault {
	fr := d.fr
	bits := slot{spaceTop, fr.base}
	n, ri := uint32(0), none
	if fr.ty != none {
		r := d.node(fr.ty)
		n, ri = r.fieldCount(), r.rest()
		if fr.op == opTagged && d.mem(bits)[n/8]>>(n%8)&1 == 0 {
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
		b := d.mem(bits)[i/8]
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
	d.close(fr.base - fr.bitsetLen(n))
	return fault{}
}

// absent finishes field i, which had no member. An option is none, and anything else is missing.
func (d *decoder) absent(r node, i uint32) fault {
	fr := d.fr
	f := d.t.field(r, i)
	if d.node(d.t.unboxed(f.ty)).kind() != meta.KindOption {
		return fault{codeMissingField, fr.at}
	}
	_, s, e := d.unbox(f.ty, fr.slot().plus(f.offset), fr.at)
	if e.Ok() && d.mem(s)[0] != 0 {
		panic("laze: unseen option not zero")
	}
	return e
}

// finishRest gathers the staged entries of the rest field, checks them as a map or entries list,
// and writes the field. It reports the first member that repeats a key, a field's or an entry's.
// Each word pushed is below the last, so the gathered words are reversed into input order.
func (d *decoder) finishRest(f field) fault {
	fr := d.fr
	u := d.node(d.t.unboxed(f.ty))
	e := d.t.elem(u)
	size := d.node(e).size()
	top := d.a.TopLen()
	o, n := fr.base, uint32(0)
	for o < top {
		w, err := d.push(4, fr.at)
		if !err.Ok() {
			return err
		}
		d.put(slot{spaceTop, w}, uint64(o+4+size), 4)
		n++
		o += 4 + size
	}
	if o != top {
		panic("laze: rest staging out of step")
	}
	perm := top + 4*n
	words := d.a.TopAt(perm)[:4*n]
	for i := range n / 2 {
		order.SwapWords(words, i, n-1-i)
	}
	err := d.arrange(perm, n, e, u.kind() == meta.KindList)
	if fr.dup != 0 {
		if err.Code == codeDuplicateKey {
			return fault{codeDuplicateKey, min(err.Offset, fr.dup)}
		}
		return fault{codeDuplicateKey, fr.dup}
	}
	if !err.Ok() {
		return err
	}
	pair, err := d.copyEntries(perm, n, e, fr.at)
	if !err.Ok() {
		return err
	}
	_, s, err := d.unbox(f.ty, fr.slot().plus(f.offset), fr.at)
	if !err.Ok() {
		return err
	}
	d.put(s, pair, 8)
	d.a.TruncateTop(top)
	return fault{}
}
