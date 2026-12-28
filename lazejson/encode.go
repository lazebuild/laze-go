package lazejson

import (
	"math"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/codec"
	htmlescape "laze.build/laze/internal/escape"
	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/layout"
	meta "laze.build/laze/internal/schema"
)

// encoder is one Marshal call's state.
type encoder struct {
	codec.Encoder
	// html writes strings through the script escapes (Encoder). count, with it, writes each string
	// as "" and counts the strings' text in n, which is then the encoder's writer.
	html, count bool
	n           counter
}

// counter is a writer that counts what it is given.
type counter uint64

func (n *counter) Write(b []byte) (int, error) {
	*n += counter(len(b))
	return len(b), nil
}

// chunk is how much of a string or of base64 bytes is written at a time, a multiple of 3 so that
// base64 pads only its end.
const chunk = 3 << 8

// encode appends the value at v of type t to out, and returns out as far as it got and a failure's
// code. It sorts in free, and grows work's free space when free is short if work is not nil.
func (e *encoder) encode(t laze.Type, v laze.View, out, free []byte, work *arena.Arena) ([]byte, codec.Code) {
	c := e.run(e.Start(t, v, out, free, work), v.Offset)
	return e.End(), c
}

func (e *encoder) run(n codec.Node, off uint32) codec.Code {
	if c := e.begin(n, off); c != 0 {
		return c
	}
	for e.Depth > 0 {
		f := e.Top()
		var c codec.Code
		switch f.Op {
		case codec.EncList:
			c = e.listStep(f)
		case codec.EncTuple:
			c = e.tupleStep(f)
		case codec.EncRecord:
			c = e.recordStep(f)
		case codec.EncCased:
			c = e.casedStep(f)
		case codec.EncMap:
			c = e.mapStep(f)
		}
		if c != 0 {
			return c
		}
		if !e.held() {
			return codec.Refused
		}
	}
	return 0
}

// held gives up the output once it is as much as e holds, but its last byte, which comma reads. It
// reports false if the writer has failed.
func (e *encoder) held() bool { return len(e.Out) < e.Hold || e.Flush(1) }

// begin writes the value of node n at off, or opens it.
func (e *encoder) begin(n codec.Node, off uint32) codec.Code {
	if k := n.Kind(); k == meta.KindOption || k == meta.KindBox {
		var null bool
		var c codec.Code
		n, off, null, c = e.Follow(n, off)
		if c != 0 {
			return c
		}
		if null {
			e.Out = append(e.Out, "null"...)
			return 0
		}
	}
	return e.value(n, off)
}

// leaf writes the value of the leaf n at off.
func (e *encoder) leaf(n codec.Node, off uint32) {
	switch n.Kind() {
	case meta.KindBool:
		if e.Mem[off] != 0 {
			e.Out = append(e.Out, "true"...)
		} else {
			e.Out = append(e.Out, "false"...)
		}
	case meta.KindS8, meta.KindS16, meta.KindS32, meta.KindS64:
		x := e.Int(off, n.Size())
		if x < 0 {
			e.int(true, -uint64(x))
		} else {
			e.int(false, uint64(x))
		}
	case meta.KindU8, meta.KindU16, meta.KindU32, meta.KindU64:
		e.int(false, e.Uint(off, n.Size()))
	case meta.KindF32:
		e.float(float64(math.Float32frombits(e.U32(off))), 32)
	case meta.KindF64:
		e.float(math.Float64frombits(e.U64(off)), 64)
	case meta.KindChar:
		var buf [utf8.UTFMax]byte
		e.string(utf8.AppendRune(buf[:0], rune(e.U32(off))))
	case meta.KindString:
		e.string(e.Str(off))
	case meta.KindEnum:
		e.string(n.Names().At(uint32(e.Uint(off, n.Size()))))
	default:
		panic("laze: not a leaf")
	}
}

func (e *encoder) value(n codec.Node, off uint32) codec.Code {
	if codec.IsLeaf(n.Kind()) {
		e.leaf(n, off)
		return 0
	}
	switch k := n.Kind(); k {
	case meta.KindFlags:
		e.flags(n, off)
	case meta.KindList, meta.KindMap:
		if k == meta.KindMap || n.Entries() {
			return e.openMap(n, off)
		}
		ptr, length := off, n.Len()
		if length == 0 {
			ptr, length = e.U32(off), e.U32(off+4)
		}
		if alphabet, ok := n.Base64(); ok {
			return e.base64(alphabet, e.Mem[ptr:ptr+length])
		}
		el := e.T.Elem(n)
		e.open('[', codec.EncFrame{Op: codec.EncList, Ty: n.Ty, Off: ptr, N: length, Aux: el.Ty, Skip: el.Size()})
	case meta.KindRecord:
		e.open('{', codec.EncFrame{Op: codec.EncRecord, Ty: n.Ty, Off: off, N: n.FieldCount(), Aux: codec.None, Skip: codec.None, Rest: n.Rest()})
	case meta.KindTuple:
		e.open('[', codec.EncFrame{Op: codec.EncTuple, Ty: n.Ty, Off: off, N: n.FieldCount()})
	case meta.KindVariant, meta.KindResult:
		switch {
		case n.Untagged():
			return e.untagged(n, off)
		case n.Tag() != nil:
			return e.tagged(n, off)
		}
		e.open('{', codec.EncFrame{Op: codec.EncCased, Ty: n.Ty, Off: off})
		e.key(n.Names().At(e.Disc(n, off)))
	case meta.Kind(layout.NodeKindTrusted):
		return codec.Unrepresentable
	default:
		panic("laze: option or box not followed")
	}
	return 0
}

// open opens the frame f, after its `[` or `{`.
func (e *encoder) open(c byte, f codec.EncFrame) {
	e.Out = append(e.Out, c)
	e.Open(f)
}

func (e *encoder) close(c byte) codec.Code {
	e.Out = append(e.Out, c)
	e.Depth--
	return 0
}

// comma writes a comma unless this is the container's first item. A finished value never ends in
// `[` or `{`, so the last byte tells which.
func (e *encoder) comma() {
	if last := e.Out[len(e.Out)-1]; last != '[' && last != '{' {
		e.Out = append(e.Out, ',')
	}
}

// key writes a member's key and its colon, after a comma unless it is the container's first.
func (e *encoder) key(k []byte) {
	run, _ := plainRun(k)
	if e.html || run < len(k) || run > chunk {
		e.comma()
		e.string(k)
		e.Out = append(e.Out, ':')
		return
	}
	out := e.Out
	if last := out[len(out)-1]; last != '[' && last != '{' {
		out = append(out, ',')
	}
	out = append(append(out, '"'), k...)
	e.Out = append(out, '"', ':')
}

// listStep writes the next element, or every element when they are leaves, which need no frame.
func (e *encoder) listStep(f *codec.EncFrame) codec.Code {
	if f.I == f.N {
		return e.close(']')
	}
	el := e.Node(f.Aux)
	if codec.IsLeaf(el.Kind()) {
		for i := range f.N {
			if i > 0 {
				e.Out = append(e.Out, ',')
			}
			e.leaf(el, f.Off+i*f.Skip)
			if !e.held() {
				return codec.Refused
			}
		}
		f.I = f.N
		return e.close(']')
	}
	off := f.Off + f.I*f.Skip
	f.I++
	e.comma()
	return e.begin(el, off)
}

func (e *encoder) tupleStep(f *codec.EncFrame) codec.Code {
	if f.I == f.N {
		return e.close(']')
	}
	field := e.T.Field(e.Node(f.Ty), f.I)
	f.I++
	e.comma()
	return e.begin(field.Node, f.Off+field.Offset)
}

func (e *encoder) casedStep(f *codec.EncFrame) codec.Code {
	if f.I == 1 {
		return e.close('}')
	}
	f.I = 1
	n := e.Node(f.Ty)
	if p := e.T.Case(n, e.Disc(n, f.Off)); p.Ty != codec.None {
		return e.begin(p, f.Off+n.PayloadOffset())
	}
	e.Out = append(e.Out, "null"...)
	return 0
}

func (e *encoder) openMap(n codec.Node, off uint32) codec.Code {
	el := e.T.Elem(n)
	ptr, length := e.U32(off), e.U32(off+4)
	e.open('{', codec.EncFrame{Op: codec.EncMap, Ty: n.Ty, Off: ptr, N: length, Aux: el.Ty, Skip: el.Size()})
	if n.Kind() == meta.KindList {
		return e.unique(el.Ty, ptr, length, el.Size())
	}
	return 0
}

func (e *encoder) mapStep(f *codec.EncFrame) codec.Code {
	if f.I == f.N {
		return e.close('}')
	}
	off := f.Off + f.I*f.Skip
	f.I++
	var buf [21]byte
	e.key(keyText(e.T.KeyPath(f.Aux).Key(e.Mem, e.Mem[off:]), &buf))
	v, off := e.Value(f.Aux, off)
	return e.begin(v, off)
}

// unique checks an entries list for a repeated key before any member is written. The key of the entry
// that repeats one is written as the next member's.
func (e *encoder) unique(el, ptr, n, size uint32) codec.Code {
	o, c := e.Repeat(el, ptr, n, size)
	if c == codec.DuplicateKey {
		e.key(e.T.KeyPath(el).Key(e.Mem, e.Mem[o:]).S)
	}
	return c
}

// recordStep writes the next member of a record: a present field, or the next entry of a rest
// field. Fields that write nothing, none options and finished rest fields, are passed over.
func (e *encoder) recordStep(f *codec.EncFrame) codec.Code {
	i, j := f.I, f.J
	if i == f.N {
		return e.close('}')
	}
	r := e.Node(f.Ty)
	names := r.Names()
	for ; i < f.N; i, j = i+1, 0 {
		if i == f.Skip {
			continue
		}
		e.Rewalk(f)
		field := e.T.Field(r, i)
		u, at := e.Deref(field.Node, f.Off+field.Offset)
		if i != f.Rest {
			if u.Kind() == meta.KindOption && e.Mem[at] == 0 {
				continue
			}
			e.key(names.At(i))
			if !codec.IsLeaf(u.Kind()) {
				f.I = i + 1
				return e.begin(u, at)
			}
			e.leaf(u, at)
			if !e.held() {
				return codec.Refused
			}
			continue
		}
		el := e.T.Elem(u)
		ptr, length, size := e.U32(at), e.U32(at+4), el.Size()
		if j < length {
			if j == 0 && u.Kind() == meta.KindList {
				if c := e.unique(el.Ty, ptr, length, size); c != 0 {
					return c
				}
			}
			f.I, f.J = i, j+1
			k := e.T.KeyPath(el.Ty).Key(e.Mem, e.Mem[ptr+j*size:]).S
			e.key(k)
			if e.Taken(f, k) {
				return codec.DuplicateKey
			}
			v, off := e.Value(el.Ty, ptr+j*size)
			return e.begin(v, off)
		}
	}
	f.I = i
	return e.close('}')
}

// tagged writes a tagged variant: a shorthand string when the payload writes no member, else an
// object whose first member is the tag, then the payload record's members.
func (e *encoder) tagged(n codec.Node, off uint32) codec.Code {
	name, f, c := e.Tagged(n, off)
	if c != 0 {
		return c
	}
	if n.Shorthand() && e.Members(&f) == 0 {
		e.string(name)
		return 0
	}
	e.open('{', f)
	e.key(n.Tag())
	e.string(name)
	return 0
}

// untagged writes an untagged payload. The payload is unrepresentable where its JSON would be a
// string that decodes as another case, or as none.
func (e *encoder) untagged(n codec.Node, off uint32) codec.Code {
	i := e.Disc(n, off)
	p := e.T.Case(n, i)
	if p.Ty == codec.None {
		e.Out = append(e.Out, "null"...)
		return 0
	}
	po := off + n.PayloadOffset()
	u, uo := e.Deref(p, po)
	c := e.T.ClassCase(n, codec.ClassString)
	other := c != codec.None && c != i
	var quoted bool
	switch u.Kind() {
	case meta.KindS64:
		x := int64(e.U64(uo))
		quoted = other && (x > jsonnum.SafeMax || x < -jsonnum.SafeMax)
	case meta.KindU64:
		quoted = other && e.U64(uo) > jsonnum.SafeMax
	case meta.KindF32:
		x := float64(math.Float32frombits(e.U32(uo)))
		quoted = math.IsNaN(x) || math.IsInf(x, 0)
	case meta.KindF64:
		x := math.Float64frombits(e.U64(uo))
		quoted = math.IsNaN(x) || math.IsInf(x, 0)
	}
	if quoted {
		return codec.Unrepresentable
	}
	return e.begin(p, po)
}

// base64 writes b as a string in base64 of the alphabet, a chunk at a time when a writer takes it.
func (e *encoder) base64(alphabet meta.Base64, b []byte) codec.Code {
	enc := base64Encodings[alphabet]
	if e.count {
		e.n += counter(enc.EncodedLen(len(b)))
		e.Out = append(e.Out, '"', '"')
		return 0
	}
	e.Out = append(e.Out, '"')
	for e.W != nil && len(b) > chunk {
		e.Out = enc.AppendEncode(e.Out, b[:chunk])
		if b = b[chunk:]; !e.held() {
			return codec.Refused
		}
	}
	e.Out = append(enc.AppendEncode(e.Out, b), '"')
	return 0
}

func (e *encoder) flags(n codec.Node, off uint32) {
	bits, names := e.Uint(off, n.Size()), n.Names()
	e.Out = append(e.Out, '[')
	for i := range names.Len() {
		if bits>>i&1 == 1 {
			e.comma()
			e.string(names.At(i))
		}
	}
	e.Out = append(e.Out, ']')
}

// string writes s, which is UTF-8, quoted as spec/json.md says, with plain runs copied whole and
// the rest escaped.
func (e *encoder) string(s []byte) {
	switch {
	case e.count:
		e.n += counter(htmlescape.JSONStringLen(s) - 2)
		e.Out = append(e.Out, '"', '"')
		return
	case e.html:
		e.Out = htmlescape.AppendJSONString(e.Out, s)
		return
	}
	e.Out = append(e.Out, '"')
	for e.W != nil && len(s) > chunk {
		e.Out = appendEscaped(e.Out, s[:chunk])
		if s = s[chunk:]; !e.held() {
			return
		}
	}
	e.Out = append(appendEscaped(e.Out, s), '"')
}

// appendEscaped appends s with what a string can't hold as it is escaped. Each escape is of one byte,
// so s may be a string cut anywhere.
func appendEscaped(out, s []byte) []byte {
	const hex = "0123456789abcdef"
	for i := 0; i < len(s); i++ {
		run, _ := plainRun(s[i:])
		out = append(out, s[i:i+run]...)
		if i += run; i == len(s) {
			break
		}
		switch c := s[i]; c {
		case '"', '\\':
			out = append(out, '\\', c)
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		case '\b':
			out = append(out, '\\', 'b')
		case '\f':
			out = append(out, '\\', 'f')
		default:
			out = append(out, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
		}
	}
	return out
}

// int writes an integer as a number up to 2^53 - 1, and otherwise as a string.
func (e *encoder) int(neg bool, m uint64) { e.Out = jsonnum.AppendInt(e.Out, neg, m) }

// float writes x as ECMAScript's Number::toString does for its width, or a string for NaN or an
// infinity.
func (e *encoder) float(x float64, bits int) { e.Out = jsonnum.AppendFloat(e.Out, x, bits) }
