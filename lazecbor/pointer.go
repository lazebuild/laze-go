package lazecbor

import (
	"math"
	"strconv"

	"laze.build/laze/internal/codec"
)

// level is an open array or map in a scan for a pointer. The key and the value of a member are an item
// each.
type level struct {
	items, total uint64 // the items that ended, and all of them if no break ends it
	key          int    // where the last key starts
	endless, kv  bool
}

// pointer returns the RFC 6901 pointer of the item that is due after msg, a message so far, which ends
// between two items. msg is well formed and at most codec.MaxDepth deep, as it is before any error that
// the codec reports, so the scan needs no checks.
func pointer(msg []byte) string {
	var stack [codec.MaxDepth]level
	depth, tagged := 0, false
	for i := 0; i < len(msg); {
		n, first, size, _ := parse(msg[i:])
		major := first >> 5
		// A tag and what follows it are one item.
		if depth > 0 && !tagged && first != firstBreak && stack[depth-1].items%2 == 0 {
			stack[depth-1].key = i
		}
		i += size
		if tagged = major == majorTag; tagged {
			continue
		}
		switch major {
		case majorBytes, majorText:
			i = text(msg, i, n, nil)
		case majorArray, majorMap:
			l := level{total: min(n, math.MaxUint32), endless: first&31 == indefinite, kv: major == majorMap}
			if l.kv {
				l.total *= 2
			}
			if l.endless || l.total > 0 {
				stack[depth] = l
				depth++
				continue
			}
		}
		if first == firstBreak {
			depth--
		}
		for ; depth > 0; depth-- {
			l := &stack[depth-1]
			if l.items++; l.endless || l.items < l.total {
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

// text returns where the string ends whose contents, of n bytes or up to a break if n is that of an
// indefinite length, start at i of msg. It appends them to out, if that is not nil.
func text(msg []byte, i int, n uint64, out *[]byte) int {
	endless := n == math.MaxUint64
	for {
		size := 0
		if endless {
			var first byte
			n, first, size, _ = parse(msg[i:])
			if first == firstBreak {
				return i + size
			}
		}
		i += size
		if out != nil {
			*out = append(*out, msg[i:i+int(n)]...)
		}
		i += int(n)
		if !endless {
			return i
		}
	}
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
	case major == majorText:
		var key []byte
		text(msg, i+size, n, &key)
		return codec.AppendSegment(out, key)
	case first == firstFalse:
		return append(out, "/false"...)
	case first == firstTrue:
		return append(out, "/true"...)
	}
	return out
}
