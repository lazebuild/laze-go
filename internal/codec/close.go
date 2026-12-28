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
	perm, n, f := d.arrange(fr.Aux, d.Node(fr.Ty).Kind() == meta.KindList)
	if !f.Ok() {
		return f
	}
	pair, f := d.copyEntries(perm, n, fr.Aux)
	if !f.Ok() {
		return f
	}
	d.Put(fr.Slot(), pair, 8)
	d.CloseFrame(fr.Base)
	return Fault{}
}

// arrange pushes the distances of the n entries of type e that the frame has staged, a word each, and
// returns the distance of the words. They are in the order of the keys, or in input order if keep. It
// checks the entries for a repeated key. Ascending keys, the common case, take one pass. Otherwise the
// words are sorted by (key, distance), in place for a map, or in a copy when keep keeps input order.
// Distances grow in input order, so the order is total.
func (d *Decoder) arrange(e uint32, keep bool) (perm, n uint32, f Fault) {
	base, at, size := d.Fr.Base, d.Fr.At, d.Node(e).Size()+4
	n = (d.A.TopLen() - base) / size
	if d.A.TopLen() != base+n*size {
		panic("laze: entry staging out of step")
	}
	if perm, f = d.Push(4*n, at); !f.Ok() {
		return 0, 0, f
	}
	path := d.T.KeyPath(e)
	keyOf := func(w uint32) order.Key { return path.Key(d.A.Bytes(), d.A.TopAt(w)) }
	words := d.A.TopAt(perm)[:4*n]
	for i := range n {
		order.SetWord(words, i, base+(i+1)*size)
	}
	ascending := true
	for i := uint32(1); i < n && ascending; i++ {
		ascending = order.Compare(keyOf(order.Word(words, i-1)), keyOf(order.Word(words, i))) < 0
	}
	if ascending {
		return perm, n, Fault{}
	}
	sorted := perm
	if keep {
		if sorted, f = d.Push(4*n, at); !f.Ok() {
			return 0, 0, f
		}
		copy(d.A.TopAt(sorted)[:4*n], d.A.TopAt(perm)[:4*n])
	}
	words = d.A.TopAt(sorted)[:4*n]
	order.Sort(words, keyOf)
	if w, ok := firstRepeat(words, keyOf); ok {
		return 0, 0, Fault{DuplicateKey, le32(d.Mem(Slot{SpaceTop, w}.Plus(size - 4)))}
	}
	d.A.TruncateTop(perm)
	return perm, n, Fault{}
}

// copyEntries copies the entries of type e at the distances in the n words at perm, in that
// order, into one allocation, returning the list or map's inline bits.
func (d *Decoder) copyEntries(perm, n, e uint32) (uint64, Fault) {
	align := d.Node(e).Align()
	p, ok := d.A.Gather(perm, n, d.Node(e).Size(), align)
	if !ok {
		return 0, Fault{TooLarge, d.Fr.At}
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

// finishRest checks the staged entries of the rest field as a map or entries list, and writes the
// field. It reports the first member that repeats a key, a field's or an entry's.
func (d *Decoder) finishRest(field Field) Fault {
	fr, top := d.Fr, d.A.TopLen()
	u := d.T.Unboxed(field.Node)
	e := d.T.Elem(u).Ty
	perm, n, f := d.arrange(e, u.Kind() == meta.KindList)
	switch {
	case f.Code == DuplicateKey && fr.dup != 0:
		return Fault{DuplicateKey, min(f.Offset, fr.dup)}
	case !f.Ok():
		return f
	case fr.dup != 0:
		return Fault{DuplicateKey, fr.dup}
	}
	pair, f := d.copyEntries(perm, n, e)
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
