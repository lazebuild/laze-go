package codec

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/order"
	meta "laze.build/laze/internal/schema"
)

// EncOp is what an open encoder frame writes.
type EncOp uint8

const (
	EncList   EncOp = iota // and fixed-length lists
	EncTuple               // and records that are arrays
	EncRecord              // and tagged variants
	EncCased
	EncMap // and entries lists
)

// EncFrame is an open container being encoded.
type EncFrame struct {
	Op    EncOp
	floor uint8  // the models' slots in use when it opened
	Ty    uint32 // the container's node; for a tagged variant, its payload record's, or None
	Off   uint32 // its inline part; a list or map's first element
	I     uint32 // items or fields done
	N     uint32 // items or fields in all
	J     uint32 // Record: entries written of rest field I
	Aux   uint32 // List, Map: the element type. Record: the tagged variant, or None
	Skip  uint32 // List, Map: the element size. Record: the field a fallback case's tag fills, or None
	Rest  uint32 // Record: the rest field, or None
}

// Encoder is the state of one encode that no format is part of. Its frames are fixed and reused
// unzeroed, as clearing 2 KiB per call would cost a small value's encode a quarter of its time.
type Encoder struct {
	T   Models
	Mem []byte
	Out []byte
	// W is what Out is given to once it holds Hold bytes, or nil to keep it.
	W    io.Writer
	Hold int
	// err is W's error, and piece the buffer that Out is in Write.
	err   error
	piece []byte
	// free is where an entries list's keys sort, and work, if not nil, the arena whose free space
	// free is, grown when it is short.
	free   []byte
	work   *arena.Arena
	Frames [MaxDepth]EncFrame
	Depth  uint32
}

// PieceAt is how much of the output Write gathers before it gives it to the writer.
const PieceAt = 4 << 10

// Write encodes to w through encode, which appends to out, sorting in work's free space. It returns a
// failure's code, or w's error.
func (e *Encoder) Write(w io.Writer, work *arena.Arena, encode func(out []byte) ([]byte, Code)) (Code, error) {
	work.Borrow()
	e.W, e.Hold = w, PieceAt
	// The caller may recover from a panic of w.
	defer func() {
		work.Return()
		e.W, e.err = nil, nil
	}()
	out, c := encode(e.piece[:0])
	if c == 0 {
		e.Give(out)
	}
	e.piece = out[:0]
	return c, e.err
}

// Give writes b to W, unless W has failed.
func (e *Encoder) Give(b []byte) {
	if e.err != nil {
		return
	}
	n, err := e.W.Write(b)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	e.err = err
}

// Flush gives W the output but its last keep bytes. It reports false if W has failed.
func (e *Encoder) Flush(keep int) bool {
	n := len(e.Out) - keep
	e.Give(e.Out[:n])
	e.Out = e.Out[:copy(e.Out, e.Out[n:])]
	return e.err == nil
}

// Start readies e to append the value at v of type t to out, and returns its node. It sorts in free,
// and grows work's free space when free is short if work is not nil.
func (e *Encoder) Start(t laze.Type, v laze.View, out, free []byte, work *arena.Arena) Node {
	e.T.Reset(t.Linked)
	e.Mem, e.Out, e.free, e.work, e.Depth = v.Arena.Bytes(), out, free, work, 0
	if e.W == nil {
		e.Hold = math.MaxInt
	}
	return e.Node(e.T.Chase(t.Index))
}

// End ends what Start started, and returns the output.
func (e *Encoder) End() []byte {
	out := e.Out
	e.Mem, e.Out, e.free, e.work = nil, nil, nil, nil
	return out
}

// Node returns node t.
func (e *Encoder) Node(t uint32) Node { return e.T.At(t) }

// U32 returns the uint32 at off.
func (e *Encoder) U32(off uint32) uint32 { return binary.LittleEndian.Uint32(e.Mem[off:]) }

// U64 returns the uint64 at off.
func (e *Encoder) U64(off uint32) uint64 { return binary.LittleEndian.Uint64(e.Mem[off:]) }

// Uint returns the unsigned integer of size bytes at off.
func (e *Encoder) Uint(off, size uint32) uint64 {
	switch size {
	case 1:
		return uint64(e.Mem[off])
	case 2:
		return uint64(binary.LittleEndian.Uint16(e.Mem[off:]))
	case 4:
		return uint64(e.U32(off))
	}
	return e.U64(off)
}

// Int returns the signed integer of size bytes at off.
func (e *Encoder) Int(off, size uint32) int64 {
	shift := 64 - 8*size
	return int64(e.Uint(off, size)<<shift) >> shift
}

// Str returns the bytes of the string at off.
func (e *Encoder) Str(off uint32) []byte {
	p := e.U32(off)
	return e.Mem[p : p+e.U32(off+4)]
}

// Disc returns the discriminant of the variant or result of node n at off.
func (e *Encoder) Disc(n Node, off uint32) uint32 { return uint32(e.Uint(off, n.DiscSize())) }

// Deref returns the node and offset that n at off reaches through boxes. A node that is no box is
// the common case, kept small enough to inline.
func (e *Encoder) Deref(n Node, off uint32) (Node, uint32) {
	if n.Kind() == meta.KindBox {
		n, off = e.unbox(n, off)
	}
	return n, off
}

func (e *Encoder) unbox(n Node, off uint32) (Node, uint32) {
	for range maxChain {
		n, off = e.T.Elem(n), e.U32(off)
		if n.Kind() != meta.KindBox {
			return n, off
		}
	}
	panic("laze: a cycle of boxes")
}

// Follow returns the node and offset that n at off reaches through boxes and options, or reports that
// it holds a none. Inside a some, a none or a payload-less untagged case would be a null, which
// decodes as the outer none, so it is Unrepresentable. Each hop crosses to another cell of Mem or
// another type, so hops are bounded by both.
func (e *Encoder) Follow(n Node, off uint32) (at Node, p uint32, null bool, c Code) {
	some := false
	for range len(e.Mem) + maxChain {
		switch n.Kind() {
		case meta.KindBox:
			off = e.U32(off)
		case meta.KindOption:
			switch {
			case e.Mem[off] != 0:
				some, off = true, off+n.PayloadOffset()
			case some:
				return n, off, false, Unrepresentable
			default:
				return n, off, true, 0
			}
		case meta.KindVariant:
			if some && n.Untagged() && e.T.Case(n, e.Disc(n, off)).Ty == None {
				return n, off, false, Unrepresentable
			}
			return n, off, false, 0
		default:
			return n, off, false, 0
		}
		n = e.T.Elem(n)
	}
	panic("laze: an option chain longer than the value")
}

// Open opens the frame f, a level of the value, so a valid value opens at most MaxDepth.
func (e *Encoder) Open(f EncFrame) {
	f.floor = uint8(e.T.n)
	e.Frames[e.Depth] = f
	e.Depth++
}

// Top returns the open frame, with the models' slots in use when it opened.
func (e *Encoder) Top() *EncFrame {
	f := &e.Frames[e.Depth-1]
	e.T.Truncate(uint32(f.floor))
	return f
}

// Rewalk drops the models' slots that a field of the frame f reached.
func (e *Encoder) Rewalk(f *EncFrame) { e.T.Truncate(uint32(f.floor)) }

// Repeat checks the n entries of size bytes and type el at ptr for a repeated key. It takes one
// ascending pass, or else sorts a permutation in the free space, 4 bytes for each entry, and is
// TooLarge if that can't hold them. It is DuplicateKey with the offset of the first entry, in list
// order, that repeats an earlier key.
func (e *Encoder) Repeat(el, ptr, n, size uint32) (uint32, Code) {
	path := e.T.KeyPath(el)
	keyOf := func(o uint32) order.Key { return path.Key(e.Mem, e.Mem[o:]) }
	ascending := true
	for i := uint32(1); i < n && ascending; i++ {
		ascending = order.Compare(keyOf(ptr+(i-1)*size), keyOf(ptr+i*size)) < 0
	}
	if ascending {
		return 0, 0
	}
	if uint64(len(e.free)) < 4*uint64(n) && e.work != nil && e.work.GrowFree(4*uint64(n)) {
		e.free = e.work.Free()
	}
	if uint64(len(e.free)) < 4*uint64(n) {
		return 0, TooLarge
	}
	words := e.free[:4*n]
	for i := range n {
		order.SetWord(words, i, ptr+i*size)
	}
	order.Sort(words, keyOf)
	o, repeat := firstRepeat(words, keyOf)
	if !repeat {
		return 0, 0
	}
	return o, DuplicateKey
}

// Taken reports whether a member k of the rest field of the record f would decode as another field, or
// as the tag of the variant that the record is a payload of.
func (e *Encoder) Taken(f *EncFrame, k []byte) bool {
	_, named := e.Node(f.Ty).Find(k)
	return named || f.Aux != None && bytes.Equal(k, e.Node(f.Aux).Tag())
}

// Value returns the node and offset of the value of the entry of type el at off.
func (e *Encoder) Value(el, off uint32) (Node, uint32) {
	r, off := e.Deref(e.Node(el), off)
	f := e.T.Field(r, 1)
	return f.Node, off + f.Offset
}

// Members counts the members that the record of the frame f has as an object, and ends the frame's
// fields with the last that has one.
func (e *Encoder) Members(f *EncFrame) uint32 {
	if f.N == 0 {
		return 0
	}
	r, floor, count, end := e.Node(f.Ty), e.T.n, uint32(0), uint32(0)
	fields := list(r.s.mem, r.l[offsets.NodeFields:], offsets.SizeofField)
	for i := range f.N {
		if i == f.Skip {
			continue
		}
		// A reference has the kind of its target, so only a box is followed.
		x := (*[offsets.SizeofField]byte)(fields[i*offsets.SizeofField:])
		k, at := meta.Kind(r.s.nodes[le32(x[4:])*offsets.SizeofNode+offsets.NodeKind]), f.Off+le32(x[:])
		if k == meta.KindBox {
			u, p := e.unbox(e.T.Field(r, i).Node, at)
			e.T.Truncate(floor)
			k, at = u.Kind(), p
		}
		n := uint32(1)
		if i == f.Rest {
			n = e.U32(at + 4)
		} else if k == meta.KindOption {
			n = uint32(e.Mem[at])
		}
		if n > 0 {
			count, end = count+n, i+1
		}
	}
	f.N = end
	return count
}

// Tagged returns how the tagged variant n at off is written: the name in its tag, and a frame for the
// members of its payload record, whose Skip is the field that the tag is in for a fallback case. A
// fallback that holds the name of another case is Unrepresentable.
func (e *Encoder) Tagged(n Node, off uint32) (name []byte, f EncFrame, c Code) {
	i := e.Disc(n, off)
	f = EncFrame{Op: EncRecord, Ty: None, Aux: n.Ty, Skip: None, Rest: None}
	p := e.T.Case(n, i)
	if p.Ty == None {
		return n.Names().At(i), f, 0
	}
	r, roff := e.Deref(p, off+n.PayloadOffset())
	f.Ty, f.Off, f.N, f.Rest = r.Ty, roff, r.FieldCount(), r.Rest()
	if n.Fallback() != i {
		return n.Names().At(i), f, 0
	}
	f.Skip = 0
	if !r.IsField(0, n.Tag()) {
		f.Skip, _ = r.Find(n.Tag())
	}
	floor := e.T.n
	field := e.T.Field(r, f.Skip)
	_, at := e.Deref(field.Node, roff+field.Offset)
	e.T.Truncate(floor)
	name = e.Str(at)
	if _, named := n.Find(name); named {
		return name, f, Unrepresentable
	}
	return name, f, 0
}
