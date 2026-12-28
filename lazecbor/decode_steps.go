package lazecbor

import (
	"bytes"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/codec"
	meta "laze.build/laze/internal/schema"
)

// Each step decodes the items of the open container up to one that opens another, or to its end.

// more reports whether the open container has another item or member, and counts it.
func (d *decoder) more() (bool, codec.Fault) {
	fr := &d.Fr
	d.T.Truncate(uint32(fr.Floor))
	if fr.Left == 0 {
		return false, codec.Fault{}
	}
	if fr.Endless {
		if end, f := d.ended(); end || !f.Ok() {
			return false, f
		}
	}
	fr.Left--
	fr.Count++
	return true, codec.Fault{}
}

func (d *decoder) listStep() codec.Fault {
	e := d.Node(d.Fr.Aux)
	for depth := d.Depth; d.Depth == depth; {
		more, f := d.more()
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
		if f := d.item(e, s); !f.Ok() {
			return f
		}
	}
	return codec.Fault{}
}

// fields decodes the array h as the record or tuple n at s. Its frame opens with the first field that
// is a container, so one that has none opens none.
func (d *decoder) fields(n codec.Node, s codec.Slot, h head) codec.Fault {
	i, floor, level := uint32(0), d.T.InUse(), d.Level
	for length := min(n.FieldCount(), h.count()); i < length && !h.endless(); i++ {
		d.T.Truncate(floor)
		field := d.T.Field(n, i)
		x, f := d.head()
		if !f.Ok() {
			return f
		}
		e, at := field.Node, s.Plus(field.Offset)
		if !codec.IsLeaf(e.Kind()) {
			d.Level = level + 1
			e, at, f = d.reach(e, at, x)
			if !f.Ok() {
				return f
			}
			if e.Ty == codec.None {
				continue
			}
			if !codec.IsLeaf(e.Kind()) {
				inner := d.Level
				d.Level = level
				d.open(codec.OpTuple, n, s, 0, 0, h)
				d.Fr.Floor, d.Fr.Count = uint8(floor), i+1
				d.Fr.Left -= i + 1
				d.Level = inner
				return d.container(e, at, x)
			}
		}
		if f := d.leaf(e, at, x); !f.Ok() {
			return f
		}
	}
	d.T.Truncate(floor)
	if i < n.FieldCount() || uint64(i) != h.n {
		d.Level = level
		d.open(codec.OpTuple, n, s, 0, 0, h)
		d.Fr.Count = i
		d.Fr.Left -= i
	}
	return codec.Fault{}
}

// tupleStep decodes the items of a tuple, of a list with a length, and of a record in the array form,
// whose fields past the last item are absent.
func (d *decoder) tupleStep() codec.Fault {
	fr := &d.Fr
	n := d.Node(fr.Ty)
	fixed := n.Kind() == meta.KindList
	var length uint32
	var e codec.Node
	if fixed {
		length, e = n.Len(), d.Node(fr.Aux)
	} else {
		length = n.FieldCount()
	}
	for depth := d.Depth; d.Depth == depth; {
		more, f := d.more()
		if !f.Ok() {
			return f
		}
		i := fr.Count
		if !more {
			if i < length && n.Kind() != meta.KindRecord {
				return codec.WrongLength.At(fr.At)
			}
			for ; i < length; i++ {
				d.T.Truncate(uint32(fr.Floor))
				if f := d.Absent(n, i); !f.Ok() {
					return f
				}
			}
			d.CloseFrame(fr.Base)
			return codec.Fault{}
		}
		if i > length {
			return codec.WrongLength.At(d.Pos)
		}
		d.Level = uint32(fr.Level)
		at := (i - 1) * fr.Next
		if !fixed {
			field := d.T.Field(n, i-1)
			e, at = field.Node, field.Offset
		}
		if f := d.item(e, fr.Slot().Plus(at)); !f.Ok() {
			return f
		}
	}
	return codec.Fault{}
}

// key reads the key h of a member that has a name.
func (d *decoder) key(h head) (codec.Text, codec.Fault) {
	if h.major() != majorText {
		return codec.Text{}, codec.BadKey.At(h.at)
	}
	return d.text(h)
}

// recordStep decodes the members of a record or tagged payload: the tag, a field, or else a rest entry.
func (d *decoder) recordStep() codec.Fault {
	fr := &d.Fr
	var r codec.Node
	fields := uint32(0)
	if fr.Ty != codec.None {
		r = d.Node(fr.Ty)
		fields = r.FieldCount()
	}
	for depth := d.Depth; d.Depth == depth; {
		more, f := d.more()
		if !f.Ok() {
			return f
		}
		if !more {
			return d.CloseRecord()
		}
		h, f := d.head()
		if !f.Ok() {
			return f
		}
		// Encoders write fields in order, so a key is first compared with the name of the next one, in
		// the window, where it is then known to be text.
		if b := d.From(d.Pos); h.major() == majorText && h.n <= uint64(len(b)) && fr.Next < fields && r.IsField(fr.Next, b[:h.n]) {
			d.Pos += uint32(h.n)
			v, s := d.Member(r, fr.Next)
			if f := d.item(v, s); !f.Ok() {
				return f
			}
			continue
		}
		k, f := d.key(h)
		if !f.Ok() {
			return f
		}
		if fr.Op == codec.OpTagged && bytes.Equal(d.Bytes(k), d.Node(fr.Aux).Tag()) {
			d.Drop(k)
			d.SeeTag()
			if f := d.skip(uint32(fr.Level)); !f.Ok() {
				return f
			}
			continue
		}
		if fr.Ty == codec.None {
			return codec.UnknownKey.At(d.Pos)
		}
		var v codec.Node
		var s codec.Slot
		if i, ok := r.Find(d.Bytes(k)); ok {
			d.Drop(k)
			v, s = d.Member(r, i)
		} else if v, s, f = d.RestMember(r, k, h.at); !f.Ok() {
			return f
		}
		if f := d.item(v, s); !f.Ok() {
			return f
		}
	}
	return codec.Fault{}
}

// mapStep decodes the members of a map or entries list.
func (d *decoder) mapStep() codec.Fault {
	kind := d.T.KeyPath(d.Fr.Aux).Kind
	for depth := d.Depth; d.Depth == depth; {
		more, f := d.more()
		if !f.Ok() {
			return f
		}
		if !more {
			return d.CloseMap()
		}
		key, f := d.mapKey(kind)
		if !f.Ok() {
			return f
		}
		if d.Full() {
			return codec.TooLarge.At(d.Pos)
		}
		v, s, f := d.Entry(key)
		if !f.Ok() {
			return f
		}
		if f := d.item(v, s); !f.Ok() {
			return f
		}
	}
	return codec.Fault{}
}

// mapKey reads the next key of a map as the inline bits of a value of kind k.
func (d *decoder) mapKey(k meta.Kind) (uint64, codec.Fault) {
	h, f := d.head()
	if !f.Ok() {
		return 0, f
	}
	major := h.major()
	switch {
	case k == meta.KindString && major == majorText:
		p, n, f := d.string(h)
		return codec.Pair(p, n, 1), f
	case k == meta.KindChar && major == majorText:
		t, f := d.text(h)
		if !f.Ok() {
			return 0, f
		}
		r, ok := codec.Rune(d.Bytes(t))
		d.Drop(t)
		if ok {
			return r, codec.Fault{}
		}
	case k == meta.KindBool && (h.first == firstFalse || h.first == firstTrue):
		return uint64(h.first & 1), codec.Fault{}
	case k >= meta.KindS8 && k <= meta.KindU64 && major <= majorNegative:
		x, c := intBits(k, h)
		return x, c.At(h.at)
	}
	return 0, codec.BadKey.At(h.at)
}

// casedStep decodes the one member of a variant or result.
func (d *decoder) casedStep() codec.Fault {
	fr := &d.Fr
	for depth := d.Depth; d.Depth == depth; {
		more, f := d.more()
		if !f.Ok() {
			return f
		}
		if !more {
			if fr.Count == 0 {
				return codec.WrongLength.At(fr.At)
			}
			d.CloseFrame(fr.Base)
			return codec.Fault{}
		}
		h, f := d.head()
		if !f.Ok() {
			return f
		}
		k, f := d.key(h)
		if !f.Ok() {
			return f
		}
		p, s, f := d.Case(d.Node(fr.Ty), k)
		if !f.Ok() {
			return f
		}
		if p.Ty != codec.None {
			f = d.item(p, s)
		} else {
			f = d.null()
		}
		if !f.Ok() {
			return f
		}
	}
	return codec.Fault{}
}

// null reads the null that a case without a payload has for one.
func (d *decoder) null() codec.Fault {
	h, f := d.head()
	if f.Ok() && h.class() != codec.ClassNull {
		return codec.WrongType.At(h.at)
	}
	return f
}

// indexedStep ends the array of a case's index and its payload.
func (d *decoder) indexedStep() codec.Fault {
	more, f := d.more()
	if !f.Ok() {
		return f
	}
	if more {
		return codec.WrongLength.At(d.Pos)
	}
	d.CloseFrame(d.Fr.Base)
	return codec.Fault{}
}

// tagged opens the map h of a tagged variant. It finds the tag, reading ahead if it isn't first, writes
// the case, and opens its payload record. If the tag was first, it is a member that has been read.
// Otherwise pos is at the first member, and the tag is read past when met.
func (d *decoder) tagged(n codec.Node, s codec.Slot, h head) codec.Fault {
	start := d.Pos
	d.Look = h.at
	first, f := d.findTag(n.Tag(), h)
	if !f.Ok() {
		return f
	}
	v, f := d.head()
	if !f.Ok() {
		return f
	}
	if v.major() != majorText {
		return codec.WrongType.At(v.at)
	}
	k, f := d.text(v)
	if !f.Ok() {
		return f
	}
	d.Look = codec.None
	if !first {
		d.Pos = start
	}
	if f := d.OpenTagged(n, s, k, v.at, h.at, first); !f.Ok() {
		return f
	}
	d.expect(h)
	if first && !h.endless() {
		d.Fr.Left--
	}
	return codec.Fault{}
}

// findTag reads ahead in the map h for the member tag, up to its value, past the others. It reports
// whether that is the first member. Each tagged variant's map is read ahead once.
func (d *decoder) findTag(tag []byte, h head) (bool, codec.Fault) {
	for i := uint32(0); i <= d.Pos; i++ {
		more, f := d.next(&h)
		if !f.Ok() {
			return false, f
		}
		if !more {
			return false, codec.MissingField.At(h.at)
		}
		at := d.Pos
		k, f := d.head()
		if !f.Ok() {
			return false, f
		}
		if k.major() == majorText {
			t, f := d.text(k)
			if !f.Ok() {
				return false, f
			}
			hit := bytes.Equal(d.Bytes(t), tag)
			d.Drop(t)
			if hit {
				return i == 0, codec.Fault{}
			}
		} else {
			d.Pos = at
			if f := d.skip(d.Level + 2); !f.Ok() {
				return false, f
			}
		}
		if f := d.skip(d.Level + 2); !f.Ok() {
			return false, f
		}
	}
	panic("laze: read-ahead read no member")
}

// past is an array or map that skip reads past: the items that it has left, a member's key and value
// apart, or that it has had if a break ends it.
type past struct {
	items       uint64
	endless, kv bool
}

// skip reads past the next item, inside a value at level open. It checks that what it holds is well
// formed, that its text is UTF-8, and that no array or map in it is past level 64. A tagged variant at
// level 64 has its members in a payload at level 65, so open may be past the limit. A tag is followed by
// its item, so a run of them is one item. Every iteration reads a head.
func (d *decoder) skip(open uint32) codec.Fault {
	depth := uint32(0)
	for {
		h, f := d.head()
		if !f.Ok() {
			return f
		}
		switch h.major() {
		case majorBytes, majorText:
			if f := d.skipString(h); !f.Ok() {
				return f
			}
		case majorArray, majorMap:
			if open+depth >= codec.MaxDepth {
				return codec.DepthLimit.At(h.at)
			}
			p := past{endless: h.endless(), kv: h.major() == majorMap}
			if !p.endless {
				p.items = uint64(h.count())
				if p.kv {
					p.items *= 2
				}
			}
			d.past[depth] = p
			depth++
		case majorTag:
			continue
		}
		for depth > 0 {
			p := &d.past[depth-1]
			if !p.endless && p.items > 0 {
				p.items--
				break
			}
			if p.endless {
				// A break where a member's value is due is no item, which the next head reports.
				if p.kv && p.items%2 == 1 {
					p.items++
					break
				}
				end, f := d.ended()
				if !f.Ok() {
					return f
				}
				if !end {
					p.items++
					break
				}
			}
			depth--
		}
		if depth == 0 {
			return codec.Fault{}
		}
	}
}

func (d *decoder) skipString(h head) codec.Fault {
	if !h.endless() {
		f := d.fit(h, h.at)
		if f.Ok() {
			d.Pos += uint32(h.n)
		}
		return f
	}
	for total := uint64(0); ; {
		c, more, f := d.chunk(h, &total)
		if !f.Ok() || !more {
			return f
		}
		if f := d.fit(c, h.at); !f.Ok() {
			return f
		}
		d.Pos += uint32(c.n)
	}
}

// list decodes the array h as the list n at s. Its elements go to the end of the arena's values as they
// are read if they are scalars, or into the slot if it has a length. Any others are staged.
func (d *decoder) list(n codec.Node, s codec.Slot, h head) codec.Fault {
	e := d.T.Elem(n)
	switch k := e.Kind(); {
	case codec.IsLeaf(k) && k != meta.KindString:
		return d.scalars(n, e, s, h)
	case n.Len() != 0:
		d.open(codec.OpTuple, n, s, e.Ty, e.Size(), h)
	default:
		d.open(codec.OpList, n, s, e.Ty, e.Size(), h)
	}
	return codec.Fault{}
}

// block is the most bytes of a list that the arena makes room for before they are read.
const block = 4 << 10

// scalars decodes the array h as the list n of scalars e at s. It opens no frame. Runs of the shortest
// encodings of the elements' kind are decoded in one loop, and any other item by itself.
func (d *decoder) scalars(n, e codec.Node, s codec.Slot, h head) codec.Fault {
	size, length, count := e.Size(), n.Len(), uint32(0)
	most, at := arena.MaxListBytes/size, s
	if length != 0 {
		most = length
	}
	for {
		more, f := d.next(&h)
		if !f.Ok() {
			return f
		}
		if !more {
			break
		}
		if count == most {
			if length != 0 {
				return codec.WrongLength.At(d.Pos)
			}
			return codec.TooLarge.At(d.Pos)
		}
		var dst []byte
		want := min((min(uint64(most-count)-1, h.n)+1)*uint64(size), block)
		if length != 0 {
			dst = d.Mem(at.Plus(count * size))[:want]
		} else {
			if count == 0 {
				p, ok := d.A.Alloc(0, e.Align())
				if !ok {
					return codec.TooLarge.At(d.Pos)
				}
				at = codec.Slot{Space: codec.SpaceArena, Off: p}
			}
			if p, ok := d.A.Reserve(uint32(want), 1); ok {
				dst = d.A.Buf()[p : p+uint32(want)]
			}
		}
		k, read := scalarRun(e, dst, d.From(d.Pos))
		if k > 0 {
			d.Pos += read
			count += k
			if length == 0 {
				d.A.SetLen(d.A.Len() + k*size)
			}
			if !h.endless() {
				h.n -= uint64(k - 1)
			}
			continue
		}
		if length == 0 {
			if _, ok := d.A.Alloc(size, 1); !ok {
				return codec.TooLarge.At(d.Pos)
			}
		}
		x, f := d.head()
		if !f.Ok() {
			return f
		}
		if f := d.leaf(e, at.Plus(count*size), x); !f.Ok() {
			return f
		}
		count++
	}
	if length != 0 {
		if count != length {
			return codec.WrongLength.At(h.at)
		}
		return codec.Fault{}
	}
	d.Put(s, codec.Pair(at.Off, count, e.Align()), 8)
	return codec.Fault{}
}
