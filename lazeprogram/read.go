package lazeprogram

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"unicode/utf8"

	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/program"
)

// le returns n little-endian bytes at off.
func le(mem []byte, off uint32, n uint32) uint64 {
	var x uint64
	for i := n; i > 0; i-- {
		x = x<<8 | uint64(mem[off+i-1])
	}
	return x
}

func u32At(mem []byte, off uint32) uint32 { return binary.LittleEndian.Uint32(mem[off:]) }

// disc returns the discriminant of the value of node n at off.
func disc(n *node, mem []byte, off uint32) uint32 { return uint32(le(mem, off, uint32(n.disc))) }

// span returns where a list's elements start and how many there are.
func span(n *node, mem []byte, off uint32) (uint32, uint32) {
	if n.length > 0 {
		return off, n.length
	}
	return u32At(mem, off), u32At(mem, off+4)
}

// read returns the slot of the value of global id t at off in memory k, which validated. Each box
// and option it follows costs a step, paid before it is followed. An option that is set adds one
// to somes, and one more than a slot counts stops the run with cost_limit (spec/program.md Reading
// from memory). With bits an enum or char reads as its bits, a uint, as equality compares the
// fields of objects.
func (m *machine) read(k uint8, t, off uint32, bits bool) (slot, bool) {
	t = m.r.b.data[t]
	n := &m.r.b.nodes[t]
	if n.kind == layout.NodeKindBox || n.kind == layout.NodeKindOption {
		return m.readIn(k, t, off, bits)
	}
	return m.valueAt(k, n, t, off, bits), true
}

// readIn is read of a box or an option.
func (m *machine) readIn(k uint8, t, off uint32, bits bool) (slot, bool) {
	b, mem := m.r.b, m.r.mems[k]
	var somes uint16
	for {
		n := &b.nodes[t]
		some := n.kind == layout.NodeKindOption
		switch {
		case some && disc(n, mem, off) == 0:
			return noneSlot.withSomes(somes), true
		case !some && n.kind != layout.NodeKindBox:
			return m.valueAt(k, n, t, off, bits).withSomes(somes), true
		}
		if !m.pay(1) {
			return slot{}, false
		}
		if some {
			if somes == math.MaxUint16 {
				m.stop = stopCost
				return slot{}, false
			}
			somes++
			off += n.align
		} else {
			off = u32At(mem, off)
		}
		t = b.elem(t)
	}
}

// peek returns the value read gives, without the optionals around it, how many those are, and the
// bytes of the value at off that are not the object's, or the elements' of the list or map, that
// it gives: those of the boxes and options around it, and a list's or map's pointer and length. It
// pays nothing, because it reads for a caller outside a run, or a value the run has paid to read.
func (m *machine) peek(k uint8, t, off uint32) (s slot, somes, around uint32) {
	b, mem := m.r.b, m.r.mems[k]
	t = b.data[t]
	around = b.nodes[t].size
	for {
		n := &b.nodes[t]
		some := n.kind == layout.NodeKindOption
		switch {
		case some && disc(n, mem, off) == 0:
			return noneSlot, somes, around
		case !some && n.kind != layout.NodeKindBox:
			s = m.valueAt(k, n, t, off, false)
			if s.kind() == kindObject || s.kind() == kindListMem && n.length > 0 {
				around -= n.size
			}
			return s, somes, around
		}
		t = b.elem(t)
		if some {
			somes++
			off += n.align
		} else {
			around += b.nodes[t].size
			off = u32At(mem, off)
		}
	}
}

// load returns the value at off of memory k that how reads with data node t (spec/program.md
// Loads), paid for as read pays.
func (m *machine) load(k uint8, how program.Load, t, off uint32) (slot, bool) {
	if how == program.LoadGeneral {
		return m.read(k, t, off, false)
	}
	return decode(m.r.mems[k], k, how, t, off), true
}

// decode returns the value at off of memory k, whose bytes are mem, of a load that its bytes alone
// give.
func decode(mem []byte, k uint8, how program.Load, t, off uint32) slot {
	at := mem[off:]
	switch how {
	case program.LoadBool:
		return boolSlot(at[0] == 1)
	case program.LoadS8:
		return intSlot(int64(int8(at[0])))
	case program.LoadU8:
		return uintSlot(uint64(at[0]))
	case program.LoadS16:
		return intSlot(int64(int16(binary.LittleEndian.Uint16(at))))
	case program.LoadU16:
		return uintSlot(uint64(binary.LittleEndian.Uint16(at)))
	case program.LoadS32:
		return intSlot(int64(int32(binary.LittleEndian.Uint32(at))))
	case program.LoadU32:
		return uintSlot(uint64(binary.LittleEndian.Uint32(at)))
	case program.LoadS64:
		return intSlot(int64(binary.LittleEndian.Uint64(at)))
	case program.LoadU64:
		return uintSlot(binary.LittleEndian.Uint64(at))
	case program.LoadF32:
		return doubleSlot(float64(math.Float32frombits(binary.LittleEndian.Uint32(at))))
	case program.LoadF64:
		return doubleSlot(math.Float64frombits(binary.LittleEndian.Uint64(at)))
	case program.LoadChar:
		var buf [4]byte
		n := utf8.EncodeRune(buf[:], rune(binary.LittleEndian.Uint32(at)))
		return strSlot(spaceInline, binary.LittleEndian.Uint32(buf[:]), uint32(n))
	case program.LoadString:
		return strSlot(uint64(k), binary.LittleEndian.Uint32(at), binary.LittleEndian.Uint32(at[4:]))
	case program.LoadList:
		return mk(kindListMem, k<<1|header, 0, binary.LittleEndian.Uint32(at[4:]), uint64(t)<<32|uint64(off))
	case program.LoadMap:
		return mk(kindMapMem, k<<1|header, 0, binary.LittleEndian.Uint32(at[4:]), uint64(t)<<32|uint64(off))
	case program.LoadObject:
		return mk(kindObject, k<<1, 0, t, uint64(off))
	}
	panic("lazeprogram: a load that takes the node")
}

// valueAt returns the slot of the value at off of memory k of data node t, which is n, no box or
// option. An enum or char is its bits if bits.
func (m *machine) valueAt(k uint8, n *node, t, off uint32, bits bool) slot {
	mem := m.r.mems[k]
	switch {
	case bits && (n.kind == layout.NodeKindEnum || n.kind == layout.NodeKindChar):
		return uintSlot(le(mem, off, n.size))
	case n.kind == layout.NodeKindEnum:
		d := disc(n, mem, off)
		if d >= n.length {
			panic("lazeprogram: an enum's case out of range")
		}
		return m.r.b.name(t, d)
	case n.kind == layout.NodeKindList && n.length > 0:
		return mk(kindListMem, k<<1, 0, n.length, uint64(m.r.b.elem(t))<<32|uint64(off))
	}
	return decode(mem, k, n.load, n.loadTy, off)
}

// text returns the bytes of the string s. An inline string is copied to buf.
func (m *machine) text(s slot, buf *[4]byte) []byte {
	off, n := uint32(s.b), s.a()
	var mem []byte
	switch sp := s.b >> 32; {
	case sp < spaceMems:
		mem = m.r.mems[sp]
	case sp == spaceText:
		mem = m.buf
	case sp == spaceInline:
		binary.LittleEndian.PutUint32(buf[:], uint32(s.b))
		return buf[:n]
	case sp == m.r.p.space:
		mem = m.r.p.mem
	default:
		mem = m.r.b.programs[sp-spaceProgram].mem
	}
	return mem[off : off+n]
}

// item returns item i of a list, or the key of entry i of a map, paid for as read pays.
func (m *machine) item(s slot, i uint32) (slot, bool) {
	switch s.kind() {
	case kindListMem:
		t, off := m.elem(s, i)
		return m.read(s.mem(), t, off, false)
	case kindListBuilt:
		return m.slot(int(s.b) + 1 + int(i)), true
	}
	return m.key(s, i), true
}

// items returns what a loop over the list or map v reads its items from, resolved once as it
// starts, which next takes. a is the size of an item, and b is where the first is. Items in memory
// are a kindListMem, with the load of one in the mark, their memory in somes, and its type in the
// high half of b. Built items are a kindListBuilt, in cells. A map's items are its keys.
func (m *machine) items(v slot) slot {
	switch v.kind() {
	case kindListBuilt:
		return mk(kindListBuilt, 0, 0, 1, v.b+1)
	case kindMapBuilt:
		return mk(kindListBuilt, 0, 0, 2, v.b+1)
	}
	b := m.r.b
	start := m.start(v)
	e := uint32(v.b >> 32)
	t, offset := e, uint32(0)
	if v.kind() == kindMapMem {
		t, offset = b.field(e, 0)
	}
	n := &b.nodes[t]
	return mk(kindListMem, uint8(n.load), uint16(v.mem()), b.nodes[e].size, uint64(n.loadTy)<<32|uint64(start+offset))
}

// next returns item i of a loop's items, paid for as read pays.
func (m *machine) next(items slot, i uint32) (slot, bool) {
	if items.kind() == kindListBuilt {
		return m.slot(int(items.b) + int(i)*int(items.a())), true
	}
	return m.load(uint8(items.somes()), program.Load(items.mark()), uint32(items.b>>32), uint32(items.b)+i*items.a())
}

// elem returns the type of the elements of a list in memory, and the offset of element i.
func (m *machine) elem(l slot, i uint32) (uint32, uint32) {
	t := uint32(l.b >> 32)
	return t, m.start(l) + i*m.r.b.nodes[t].size
}

// start returns where the elements of the list or map in memory l start, read from its header if
// it has one.
func (m *machine) start(l slot) uint32 {
	if l.mark()&header == 0 {
		return uint32(l.b)
	}
	return u32At(m.r.mems[l.mem()], uint32(l.b))
}

// key returns the key of entry i of a map. A key in memory is a scalar or a string, so it is read
// for nothing.
func (m *machine) key(mp slot, i uint32) slot {
	if mp.kind() == kindMapBuilt {
		return m.slot(int(mp.b) + 1 + 2*int(i))
	}
	t, off := m.part(mp, i, 0)
	s, _, _ := m.peek(mp.mem(), t, off)
	return s
}

// value returns the value of entry i of a map, paid for as read pays.
func (m *machine) value(mp slot, i uint32) (slot, bool) {
	if mp.kind() == kindMapBuilt {
		return m.slot(int(mp.b) + 2 + 2*int(i)), true
	}
	t, off := m.part(mp, i, 1)
	return m.read(mp.mem(), t, off, false)
}

// part returns the type and offset of the key, part 0, or the value, part 1, of entry i of a map
// in memory.
func (m *machine) part(mp slot, i, part uint32) (uint32, uint32) {
	e, off := m.elem(mp, i)
	t, o := m.r.b.field(e, part)
	return t, off + o
}

// find returns the entry of key k in the map mp. The keys of a map are of one kind, and a number k is
// converted to it. A k that does not convert without loss is in no entry.
func (m *machine) find(mp, k slot) (uint32, bool) {
	n := int(mp.a())
	if n == 0 {
		return 0, false
	}
	if mp.kind() == kindMapMem {
		return m.findMem(mp, k)
	}
	at := int(mp.b) + 1
	switch t := m.slot(at).tag(); t {
	case kindInt, kindUint:
		var ok bool
		if k, ok = numberAs(k, t); !ok {
			return 0, false
		}
	default:
		if k.tag() != t {
			return 0, false
		}
	}
	lo, hi := 0, n
	for lo < hi {
		mid := lo + (hi-lo)/2
		switch m.keyOrder(m.slot(at+2*mid), k) {
		case -1:
			lo = mid + 1
		case 1:
			hi = mid
		default:
			return uint32(mid), true
		}
	}
	return 0, false
}

// These are the kinds of key a map in memory takes, as its probe.
const (
	probeBool = iota
	probeInt
	probeUint
	probeChar
	probeStr
)

// findMem is find in a map in memory.
func (m *machine) findMem(mp, k slot) (uint32, bool) {
	b, mem := m.r.b, m.r.mems[mp.mem()]
	e := uint32(mp.b >> 32)
	kt, ko := b.field(e, 0)
	var (
		probe int
		x     uint64
		str   []byte
		buf   [4]byte
	)
	switch kn := b.nodes[kt].kind; kn {
	case layout.NodeKindBool:
		if k.tag() != kindBool {
			return 0, false
		}
		probe, x = probeBool, k.b
	case layout.NodeKindS8, layout.NodeKindS16, layout.NodeKindS32, layout.NodeKindS64:
		i, ok := numberAs(k, kindInt)
		if !ok {
			return 0, false
		}
		probe, x = probeInt, i.b
	case layout.NodeKindU8, layout.NodeKindU16, layout.NodeKindU32, layout.NodeKindU64:
		u, ok := numberAs(k, kindUint)
		if !ok {
			return 0, false
		}
		probe, x = probeUint, u.b
	case layout.NodeKindChar:
		if k.tag() != kindStr {
			return 0, false
		}
		p := m.text(k, &buf)
		r, n := utf8.DecodeRune(p)
		if n == 0 || n != len(p) {
			return 0, false
		}
		probe, x = probeChar, uint64(r)
	case layout.NodeKindString:
		if k.tag() != kindStr {
			return 0, false
		}
		probe, str = probeStr, m.text(k, &buf)
	default:
		return 0, false
	}
	stride, size := b.nodes[e].size, b.nodes[kt].size
	first := m.start(mp)
	lo, hi := uint32(0), mp.a()
	for lo < hi {
		mid := lo + (hi-lo)/2
		off := first + mid*stride + ko
		var c int
		switch probe {
		case probeBool, probeUint:
			c = cmp.Compare(le(mem, off, size), x)
		case probeInt:
			shift := 64 - 8*size
			c = cmp.Compare(int64(le(mem, off, size)<<shift)>>shift, int64(x))
		case probeChar:
			c = cmp.Compare(u32At(mem, off), uint32(x))
		default:
			ptr, n := u32At(mem, off), u32At(mem, off+4)
			c = bytes.Compare(mem[ptr:ptr+n], str)
		}
		switch c {
		case -1:
			lo = mid + 1
		case 1:
			hi = mid
		default:
			return mid, true
		}
	}
	return 0, false
}

// numberAs returns the number k as an int or a uint, as to says, if it converts without loss.
func numberAs(k slot, to uint8) (slot, bool) {
	switch t := k.tag(); {
	case t == to:
		return k, true
	case t == kindInt && to == kindUint:
		return uintSlot(k.b), int64(k.b) >= 0
	case t == kindUint && to == kindInt:
		return intSlot(int64(k.b)), k.b <= math.MaxInt64
	case t == kindDouble && to == kindInt:
		x, ok := doubleToInt(k.double())
		return intSlot(x), ok
	case t == kindDouble && to == kindUint:
		x, ok := doubleToUint(k.double())
		return uintSlot(x), ok
	}
	return slot{}, false
}

// keyOrder orders two keys of a map, which are of one kind: ints as signed, strings by their bytes.
func (m *machine) keyOrder(x, y slot) int {
	switch x.kind() {
	case kindInt:
		return cmp.Compare(int64(x.b), int64(y.b))
	case kindStr:
		var bx, by [4]byte
		return bytes.Compare(m.text(x, &bx), m.text(y, &by))
	}
	return cmp.Compare(x.b, y.b)
}

// doubleToInt returns d as an int, if it converts without loss.
func doubleToInt(d float64) (int64, bool) {
	i, ok := checkedInt(d)
	return i, ok && float64(i) == d
}

func doubleToUint(d float64) (uint64, bool) {
	u, ok := checkedUint(d)
	return u, ok && float64(u) == d
}

// checkedInt returns d truncated to an int, if it is in range.
func checkedInt(d float64) (int64, bool) {
	if !(d > math.MinInt64 && d < math.MaxInt64) {
		return 0, false
	}
	return int64(d), true
}

func checkedUint(d float64) (uint64, bool) {
	if !(d >= 0 && d < 18446744073709551616.0) {
		return 0, false
	}
	return uint64(d), true
}

// numCmp orders two numbers of any kinds, as cel-go orders them. ok is false for a NaN or an
// operand that is not a number.
func numCmp(x, y slot) (int, bool) {
	tx, ty := x.tag(), y.tag()
	if tx == kindDouble && x.double() != x.double() || ty == kindDouble && y.double() != y.double() {
		return 0, false
	}
	a, b := x.b, y.b
	switch {
	case tx == kindInt && ty == kindInt:
		return cmp.Compare(int64(a), int64(b)), true
	case tx == kindUint && ty == kindUint:
		return cmp.Compare(a, b), true
	case tx == kindDouble && ty == kindDouble:
		return cmp.Compare(x.double(), y.double()), true
	case tx == kindInt && ty == kindUint:
		return intUint(int64(a), b), true
	case tx == kindUint && ty == kindInt:
		return -intUint(int64(b), a), true
	case tx == kindDouble && ty == kindInt:
		return doubleInt(x.double(), int64(b)), true
	case tx == kindInt && ty == kindDouble:
		return -doubleInt(y.double(), int64(a)), true
	case tx == kindDouble && ty == kindUint:
		return doubleUint(x.double(), b), true
	case tx == kindUint && ty == kindDouble:
		return -doubleUint(y.double(), a), true
	}
	return 0, false
}

func intUint(i int64, u uint64) int {
	if i < 0 || u > math.MaxInt64 {
		return -1
	}
	return cmp.Compare(i, int64(u))
}

func doubleInt(d float64, i int64) int {
	switch {
	case d < math.MinInt64:
		return -1
	case d > math.MaxInt64:
		return 1
	}
	return cmp.Compare(d, float64(i))
}

func doubleUint(d float64, u uint64) int {
	switch {
	case d < 0:
		return -1
	case d > math.MaxUint64:
		return 1
	}
	return cmp.Compare(d, float64(u))
}
