package lazeprogram

import (
	"encoding/binary"
	"unicode/utf8"
)

// These are the ops of a regex instruction (spec/program.md Regular expressions).
const (
	reFail  = 0 // matches nothing
	reMatch = 1 // ends a match
	reAlt   = 2 // continues at out and at word 1
	reEmpty = 3 // continues at out if every condition in bits 4 to 9 holds
	reNop   = 4 // continues at out
	reRune  = 5 // reads one rune of the set at word 1, then continues at out
)

// These are the conditions of an empty width, as Go's syntax.EmptyOp has them.
const (
	emptyBeginLine      = 1
	emptyEndLine        = 2
	emptyBeginText      = 4
	emptyEndText        = 8
	emptyWordBoundary   = 16
	emptyNoWordBoundary = 32
)

// reScratch returns the bytes of scratch a match of a program of insts instructions works in, a
// word per instruction for each of: the mark of the position that last reached it, the threads at
// the current position and at the next, and the stack a closure adds threads from.
func reScratch(insts uint32) int { return 4 * 4 * int(insts) }

// reWork is what a match works in: each instruction's mark, the number of the position whose
// threads last reached it, and the stack of a closure. pos is the number of the position whose
// threads are being added, from 1. A string holds fewer than 2^28 bytes, so it never wraps.
type reWork struct {
	marks, stack []byte
	pos          uint32
}

// reach marks pc reached at this position, reporting whether it was not yet.
func (w *reWork) reach(pc uint32) bool {
	m := w.marks[4*pc : 4*pc+4]
	if binary.LittleEndian.Uint32(m) == w.pos {
		return false
	}
	binary.LittleEndian.PutUint32(m, w.pos)
	return true
}

// threads is the threads at one position: the reRunes they wait at.
type threads struct {
	pcs []byte
	n   int
}

func (re *regex) insts() uint32 { return uint32(len(re.code) / 2) }

// match reports whether s, valid UTF-8, contains a match, with scratch the reScratch of a program
// at least this large. It is an unanchored Pike VM over its code points, each taking at most one
// step per instruction. While no thread is alive and the program starts with a reRune, the match
// skips to the next rune of that set, so a search for a literal looks at each rune once.
func (re *regex) match(s []byte, scratch []byte) bool {
	n := 4 * len(re.code) / 2
	marks, now, next := scratch[:n], threads{pcs: scratch[n : 2*n]}, threads{pcs: scratch[2*n : 3*n]}
	clear(marks)
	w := reWork{marks, scratch[3*n : 4*n], 1}
	// The set of the first rune of every match, if the program reads one before anything else.
	first := re.start
	for range n / 4 {
		if re.code[2*first]&7 != reNop {
			break
		}
		first = re.code[2*first] >> 16
	}
	set, skip := re.code[2*first+1], re.code[2*first]&7 == reRune
	prev, cur, at := rune(-1), rune(-1), 0
	if len(s) > 0 {
		var k int
		cur, k = utf8.DecodeRune(s)
		at = k
	}
	for {
		if now.n == 0 && skip {
			moved := false
			for cur >= 0 && !re.has(set, uint32(cur)) {
				prev, cur, moved = cur, -1, true
				if at < len(s) {
					var k int
					cur, k = utf8.DecodeRune(s[at:])
					at += k
				}
			}
			if moved {
				w.pos++
			}
		}
		if re.add(&now, re.start, emptyContext(prev, cur), &w) {
			return true
		}
		if cur < 0 {
			return false
		}
		after := rune(-1)
		if at < len(s) {
			var k int
			after, k = utf8.DecodeRune(s[at:])
			at += k
		}
		ctx := emptyContext(cur, after)
		w.pos++
		next.n = 0
		for i := 0; i < now.n; i++ {
			pc := binary.LittleEndian.Uint32(now.pcs[4*i:])
			if re.has(re.code[2*pc+1], uint32(cur)) && re.add(&next, re.code[2*pc]>>16, ctx, &w) {
				return true
			}
		}
		now, next = next, now
		prev, cur = cur, after
	}
}

// add adds the threads that pc reaches without reading, if this position's threads have not
// reached it already, reporting whether one matches. Each instruction is reached once per
// position, so the stack holds at most one word per instruction.
func (re *regex) add(list *threads, pc uint32, ctx uint8, w *reWork) bool {
	if !w.reach(pc) {
		return false
	}
	top := 0
	for {
		w0 := re.code[2*pc]
		out := w0 >> 16
		var goOn bool
		switch w0 & 7 {
		case reRune:
			binary.LittleEndian.PutUint32(list.pcs[4*list.n:], pc)
			list.n++
		case reMatch:
			return true
		case reAlt:
			if other := re.code[2*pc+1]; w.reach(other) {
				binary.LittleEndian.PutUint32(w.stack[4*top:], other)
				top++
			}
			goOn = w.reach(out)
		case reNop:
			goOn = w.reach(out)
		case reEmpty:
			goOn = uint8(w0>>4)&0x3f&^ctx == 0 && w.reach(out)
		}
		switch {
		case goOn:
			pc = out
		case top > 0:
			top--
			pc = binary.LittleEndian.Uint32(w.stack[4*top:])
		default:
			return false
		}
	}
}

// has reports whether rune r is in the set at offset at of ranges: by its one pair, by its bit for
// an ASCII rune, else by binary search over its pairs. A set is a count c, if c is above 1 four
// words whose bits 0 to 127 hold its ASCII runes, then c pairs lo, hi, ascending and disjoint.
func (re *regex) has(at, r uint32) bool {
	rs := re.ranges
	n := rs[at]
	if n == 1 {
		return rs[at+1] <= r && r <= rs[at+2]
	}
	if r < 128 {
		return n > 0 && rs[at+1+r/32]>>(r%32)&1 != 0
	}
	lo, hi := uint32(0), n
	for lo < hi {
		mid := (lo + hi) / 2
		if rs[at+6+2*mid] < r {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < n && rs[at+5+2*lo] <= r
}

// emptyContext is Go's syntax.EmptyOpContext, where -1 is the edge of the text.
func emptyContext(r1, r2 rune) uint8 {
	var op uint8 = emptyNoWordBoundary
	var boundary uint8
	switch {
	case isWordChar(r1):
		boundary = 1
	case r1 == '\n':
		op |= emptyBeginLine
	case r1 < 0:
		op |= emptyBeginText | emptyBeginLine
	}
	switch {
	case isWordChar(r2):
		boundary ^= 1
	case r2 == '\n':
		op |= emptyEndLine
	case r2 < 0:
		op |= emptyEndText | emptyEndLine
	}
	if boundary != 0 {
		op ^= emptyWordBoundary | emptyNoWordBoundary
	}
	return op
}

// isWordChar reports whether r is an ASCII letter, digit or _, as Go's syntax.IsWordChar.
func isWordChar(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_'
}
