package lazecbor

import (
	"math"
	"strconv"

	"laze.build/laze/internal/codec"
)

// level is an open array or map in a scan for a pointer, or a string in chunks. The key and the value of
// a member are an item each.
type level struct {
	items, total uint64 // the items that ended, and all of them, or more than msg holds if a break ends it
	key          int    // where the last key starts
	kv           bool
}

// pointer returns the RFC 6901 pointer of the item that is due after msg, a message so far, which ends
// between two items. msg is well formed and at most codec.MaxDepth deep, as it is before any error that
// the codec reports, so the scan needs no checks.
func pointer(msg []byte) string {
	var stack [codec.MaxDepth + 1]level
	depth, tagged := 0, false
	for i := 0; i < len(msg); {
		n, first, size, _ := parse(msg[i:])
		major := first >> 5
		// A tag and what follows it are one item.
		if depth > 0 && !tagged && stack[depth-1].items%2 == 0 {
			stack[depth-1].key = i
		}
		i += size
		if tagged = major == majorTag; tagged {
			continue
		}
		l := level{kv: major == majorMap}
		switch {
		case first == firstBreak:
			depth--
		case first&31 == indefinite:
			l.total = math.MaxUint64
		case major == majorBytes, major == majorText:
			i += int(n)
		case major == majorArray:
			l.total = n
		case major == majorMap:
			l.total = 2 * min(n, math.MaxUint32)
		}
		if l.total > 0 {
			stack[depth] = l
			depth++
			continue
		}
		for ; depth > 0; depth-- {
			l := &stack[depth-1]
			if l.items++; l.items < l.total {
				break
			}
		}
	}
	var buf [64]byte
	out := buf[:0]
	for _, l := range stack[:depth] {
		switch {
		case !l.kv:
			out = strconv.AppendUint(append(out, '/'), l.items, 10)
		case l.items%2 == 1:
			out = appendKey(out, msg, l.key)
		}
	}
	return string(out)
}

// appendKey appends the key at i of msg to the pointer out. A key that is not a text, an integer or a
// bool adds nothing.
func appendKey(out, msg []byte, i int) []byte {
	n, first, size, _ := parse(msg[i:])
	switch major := first >> 5; {
	case major == majorUint:
		return strconv.AppendUint(append(out, '/'), n, 10)
	case major == majorNegative && n == math.MaxUint64:
		return append(out, "/-18446744073709551616"...)
	case major == majorNegative:
		return strconv.AppendUint(append(out, "/-"...), n+1, 10)
	case major == majorText && first&31 != indefinite:
		return codec.AppendSegment(out, msg[i+size:][:n])
	case major == majorText:
		var key []byte
		for i += size; msg[i] != firstBreak; i += size + int(n) {
			n, _, size, _ = parse(msg[i:])
			key = append(key, msg[i+size:][:n]...)
		}
		return codec.AppendSegment(out, key)
	case first == firstFalse, first == firstTrue:
		return strconv.AppendBool(append(out, '/'), first == firstTrue)
	}
	return out
}
