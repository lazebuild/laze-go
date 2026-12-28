package lazecbor

import (
	"encoding/binary"
	"math/bits"

	"laze.build/laze/internal/codec"
	meta "laze.build/laze/internal/schema"
)

// scalarRun decodes the scalars n that src starts with into dst, as many as dst has room for, up to the
// first that is out of range or not of the encoding that its kind is written in, or that is within 9
// bytes of the end of src. It returns how many, and the bytes read.
func scalarRun(n codec.Node, dst, src []byte) (uint32, uint32) {
	switch n.Kind() {
	case meta.KindBool:
		return boolRun(dst, src)
	case meta.KindF32:
		return f32Run(dst, src)
	case meta.KindF64:
		return f64Run(dst, src)
	case meta.KindChar, meta.KindEnum:
		return 0, 0
	}
	return intRun(n.Kind(), int(n.Size()), dst, src)
}

func boolRun(dst, src []byte) (uint32, uint32) {
	n := min(len(dst), len(src))
	for i := range n {
		if src[i]&^1 != firstFalse {
			return uint32(i), uint32(i)
		}
		dst[i] = src[i] & 1
	}
	return uint32(n), uint32(n)
}

func f64Run(dst, src []byte) (uint32, uint32) {
	k := uint32(0)
	for ; len(dst) >= 8 && len(src) >= 9 && src[0] == firstDouble; k++ {
		binary.LittleEndian.PutUint64(dst, binary.BigEndian.Uint64(src[1:]))
		dst, src = dst[8:], src[9:]
	}
	return k, 9 * k
}

func f32Run(dst, src []byte) (uint32, uint32) {
	k := uint32(0)
	for ; len(dst) >= 4 && len(src) >= 5 && src[0] == firstSingle; k++ {
		binary.LittleEndian.PutUint32(dst, binary.BigEndian.Uint32(src[1:]))
		dst, src = dst[4:], src[5:]
	}
	return k, 5 * k
}

func intRun(k meta.Kind, size int, dst, src []byte) (uint32, uint32) {
	at, count := 0, uint32(0)
	for len(dst) >= size && at+9 <= len(src) {
		b := src[at : at+9]
		n, width := uint64(b[0]&31), 0
		if n > 27 || b[0] >= majorBytes<<5 {
			break
		}
		if n >= 24 {
			// The number is the first 1, 2, 4 or 8 of the 8 bytes after the first.
			width = 1 << (n - 24)
			n = binary.BigEndian.Uint64(b[1:]) >> (64 - 8*width)
		}
		x, ok := codec.IntBits(k, b[0]>>5 == majorNegative, n)
		if !ok {
			break
		}
		switch size {
		case 1:
			dst[0] = byte(x)
		case 2:
			binary.LittleEndian.PutUint16(dst, uint16(x))
		case 4:
			binary.LittleEndian.PutUint32(dst, uint32(x))
		default:
			binary.LittleEndian.PutUint64(dst, x)
		}
		dst = dst[size:]
		at += 1 + width
		count++
	}
	return count, uint32(at)
}

// leafRun writes the leaves n that src has, as many as the output has room for without growing, and
// returns how many. It writes none that are text.
func (e *encoder) leafRun(n codec.Node, src []byte) uint32 {
	at := len(e.Out)
	out := e.Out[:cap(e.Out)]
	k, size := uint32(0), 0
	switch n.Kind() {
	case meta.KindBool:
		k = uint32(min(len(src), len(out)-at))
		for i, b := range src[:k] {
			out[at+i] = firstFalse | b
		}
		size = int(k)
	case meta.KindF32:
		k, size = appendF32s(out[at:], src)
	case meta.KindF64:
		k, size = appendF64s(out[at:], src)
	case meta.KindString, meta.KindChar, meta.KindEnum:
	default:
		k, size = appendInts(out[at:], src, n.Kind(), int(n.Size()))
	}
	e.Out = out[:at+size]
	return k
}

func appendF32s(out, src []byte) (uint32, int) {
	k := 0
	for ; len(src) >= 4 && len(out) >= 5; k++ {
		out[0] = firstSingle
		binary.BigEndian.PutUint32(out[1:], binary.LittleEndian.Uint32(src))
		src, out = src[4:], out[5:]
	}
	return uint32(k), 5 * k
}

func appendF64s(out, src []byte) (uint32, int) {
	k := 0
	for ; len(src) >= 8 && len(out) >= 9; k++ {
		out[0] = firstDouble
		binary.BigEndian.PutUint64(out[1:], binary.LittleEndian.Uint64(src))
		src, out = src[8:], out[9:]
	}
	return uint32(k), 9 * k
}

// headSizes has the low bits of the first byte of a head whose number has that many bytes, and how many
// bytes follow it.
var headSizes = [9]struct{ low, width uint8 }{{24, 1}, {24, 1}, {25, 2}, {26, 4}, {26, 4}, {27, 8}, {27, 8}, {27, 8}, {27, 8}}

func appendInts(out, src []byte, k meta.Kind, size int) (uint32, int) {
	count, at := uint32(0), 0
	signed := k == meta.KindS8 || k == meta.KindS16 || k == meta.KindS32 || k == meta.KindS64
	for len(src) >= size && at+9 <= len(out) {
		var n uint64
		switch size {
		case 1:
			n = uint64(src[0])
		case 2:
			n = uint64(binary.LittleEndian.Uint16(src))
		case 4:
			n = uint64(binary.LittleEndian.Uint32(src))
		default:
			n = binary.LittleEndian.Uint64(src)
		}
		major := byte(majorUint)
		if signed {
			shift := 64 - 8*size
			x := int64(n<<shift) >> shift
			sign := x >> 63
			major, n = majorNegative<<5&byte(sign), uint64(x^sign)
		}
		b := out[at : at+9]
		if n < 24 {
			b[0] = major | byte(n)
			at++
		} else {
			h := headSizes[(bits.Len64(n)+7)/8]
			b[0] = major | h.low
			binary.BigEndian.PutUint64(b[1:], n<<(64-8*h.width))
			at += 1 + int(h.width)
		}
		src = src[size:]
		count++
	}
	return count, at
}
