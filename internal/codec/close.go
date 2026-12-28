package codec

import (
	"laze.build/laze/internal/order"
	meta "laze.build/laze/internal/schema"
)

// CloseList copies the staged elements, at their final size, into one allocation. The top grows
// down, so they are staged last first.
func (d *Decoder) CloseList() Fault {
	fr := &d.Fr
	n, size, align := fr.Count, fr.Next, d.Node(fr.Aux).Align()
	if d.A.TopLen() != fr.Base+n*size {
		panic("laze: list staging out of step")
	}
	p, ok := d.A.CopyDown(fr.Base, n, size, align)
	if !ok {
		return Fault{TooLarge, fr.At}
	}
	d.Put(fr.Slot(), Pair(p, n, align), 8)
	d.CloseFrame(fr.Base)
	return Fault{}
}

// CloseMap writes the open map, in the order of its keys, or entries list, in input order.
func (d *Decoder) CloseMap() Fault {
	fr := d.Fr
	n := fr.Count
	if d.A.TopLen() != fr.Base+n*(fr.Next+4) {
		panic("laze: map staging out of step")
	}
	perm, f := d.Push(4*n, fr.At)
	if !f.Ok() {
		return f
	}
	words := d.A.TopAt(perm)[:4*n]
	for i := range n {
		order.SetWord(words, i, fr.Base+(i+1)*(fr.Next+4))
	}
	if f := d.arrange(perm, n, fr.Aux, fr.Op == OpEntries); !f.Ok() {
		return f
	}
	pair, f := d.copyEntries(perm, n, fr.Aux, fr.At)
	if !f.Ok() {
		return f
	}
	d.Put(fr.Slot(), pair, 8)
	d.CloseFrame(fr.Base)
	return Fault{}
}

// arrange checks the staged entries of type e at the distances in the n words at perm for a
// repeated key. Ascending keys, the common case, take one pass. Otherwise the words are sorted by
// (key, distance), in place for a map, or in a copy when keep keeps input order. Distances grow
// in input order, so the order is total.
func (d *Decoder) arrange(perm, n, e uint32, keep bool) Fault {
	path := d.T.KeyPath(e)
	keyOf := func(w uint32) order.Key { return path.Key(d.A.Bytes(), d.A.TopAt(w)) }
	words := d.A.TopAt(perm)[:4*n]
	ascending := true
	for i := uint32(1); i < n && ascending; i++ {
		ascending = order.Compare(keyOf(order.Word(words, i-1)), keyOf(order.Word(words, i))) < 0
	}
	if ascending {
		return Fault{}
	}
	sorted := perm
	if keep {
		s, f := d.Push(4*n, d.Fr.At)
		if !f.Ok() {
			return f
		}
		copy(d.A.TopAt(s)[:4*n], d.A.TopAt(perm)[:4*n])
		sorted = s
	}
	words = d.A.TopAt(sorted)[:4*n]
	order.Sort(words, keyOf)
	if w, ok := firstRepeat(words, keyOf); ok {
		return Fault{DuplicateKey, le32(d.Mem(Slot{SpaceTop, w}.Plus(d.Node(e).Size())))}
	}
	d.A.TruncateTop(perm)
	return Fault{}
}

// copyEntries copies the entries of type e at the distances in the n words at perm, in that
// order, into one allocation, returning the list or map's inline bits.
func (d *Decoder) copyEntries(perm, n, e, at uint32) (uint64, Fault) {
	align := d.Node(e).Align()
	p, ok := d.A.Gather(perm, n, d.Node(e).Size(), align)
	if !ok {
		return 0, Fault{TooLarge, at}
	}
	return Pair(p, n, align), Fault{}
}

// CloseRecord finishes the rest field, which reports the first repeated key, or else reports a
// repeated field. Then it visits only the unseen fields, a byte of the seen bitset at a time.
func (d *Decoder) CloseRecord() Fault {
	fr := d.Fr
	bits := Slot{SpaceTop, fr.Base}
	n, rest := uint32(0), None
	if fr.Ty != None {
		r := d.Node(fr.Ty)
		n, rest = r.FieldCount(), r.Rest()
	}
	if fr.Op == OpTagged && d.Mem(bits)[n/8]>>(n%8)&1 == 0 {
		panic("laze: tag not seen")
	}
	switch {
	case rest != None:
		d.see(rest)
		if f := d.finishRest(d.T.Field(d.Node(fr.Ty), rest)); !f.Ok() {
			return f
		}
	case fr.dup != 0:
		return Fault{DuplicateKey, fr.dup}
	}
	for i := uint32(0); i < n; {
		b := d.Mem(bits)[i/8]
		if i%8 == 0 && b == 0xff {
			i += 8
			continue
		}
		if b>>(i%8)&1 == 0 {
			d.T.Truncate(uint32(fr.Floor))
			if f := d.Absent(d.Node(fr.Ty), i); !f.Ok() {
				return f
			}
		}
		i++
	}
	d.CloseFrame(fr.Base - fr.bitsetLen(n))
	return Fault{}
}

// Absent finishes field i of the open record r, which had no member or item. An option is none, and
// anything else is missing.
func (d *Decoder) Absent(r Node, i uint32) Fault {
	fr := &d.Fr
	f := d.T.Field(r, i)
	if d.T.Unboxed(f.Node).Kind() != meta.KindOption {
		return Fault{MissingField, fr.At}
	}
	_, _, fault := d.Unbox(f.Node, fr.Slot().Plus(f.Offset), fr.At)
	return fault
}

// finishRest gathers the staged entries of the rest field, checks them as a map or entries list,
// and writes the field. It reports the first member that repeats a key, a field's or an entry's.
// Each word pushed is below the last, so the gathered words are reversed into input order.
func (d *Decoder) finishRest(field Field) Fault {
	fr := d.Fr
	u := d.T.Unboxed(field.Node)
	e := d.T.Elem(u)
	size := e.Size()
	top := d.A.TopLen()
	o, n := fr.Base, uint32(0)
	for o < top {
		w, f := d.Push(4, fr.At)
		if !f.Ok() {
			return f
		}
		d.Put(Slot{SpaceTop, w}, uint64(o+4+size), 4)
		n++
		o += 4 + size
	}
	if o != top {
		panic("laze: rest staging out of step")
	}
	perm := top + 4*n
	words := d.A.TopAt(perm)[:4*n]
	for i := range n / 2 {
		order.SwapWords(words, i, n-1-i)
	}
	f := d.arrange(perm, n, e.Ty, u.Kind() == meta.KindList)
	switch {
	case f.Code == DuplicateKey && fr.dup != 0:
		return Fault{DuplicateKey, min(f.Offset, fr.dup)}
	case !f.Ok():
		return f
	case fr.dup != 0:
		return Fault{DuplicateKey, fr.dup}
	}
	pair, f := d.copyEntries(perm, n, e.Ty, fr.At)
	if !f.Ok() {
		return f
	}
	_, s, f := d.Unbox(field.Node, fr.Slot().Plus(field.Offset), fr.At)
	if !f.Ok() {
		return f
	}
	d.Put(s, pair, 8)
	d.A.TruncateTop(top)
	return Fault{}
}
