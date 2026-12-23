package lazeprogram

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
	"strconv"
	"unicode/utf8"

	"laze.build/laze/internal/jsonnum"
	"laze.build/laze/internal/program"
)

// call runs builtin b on args, none an error and each of the type b takes, with cel-go's semantics.
// String lengths count UTF-8 bytes, and string indexes code points. Every search is linear in the
// worst case.
func (m *machine) call(b program.Builtin, args []slot) (slot, bool) {
	x := args[0]
	// A string builtin pays for the strings it reads.
	if n := int(strArgs[b]); n > 0 {
		var in uint64
		for _, a := range args[:n] {
			in += uint64(a.a())
		}
		if !m.payBytes(in) {
			return slot{}, false
		}
	}
	var b0, b1, b2 [4]byte
	switch b {
	case program.BuiltinSize:
		if x.kind() != kindStr {
			return intSlot(int64(x.a())), true
		}
		if !m.payBytes(uint64(x.a())) {
			return slot{}, false
		}
		return intSlot(int64(runeCount(m.text(x, &b0)))), true
	case program.BuiltinContains, program.BuiltinStartsWith, program.BuiltinEndsWith:
		s, t := m.text(x, &b0), m.text(args[1], &b1)
		switch b {
		case program.BuiltinContains:
			return boolSlot(index(s, t) >= 0), true
		case program.BuiltinStartsWith:
			return boolSlot(bytes.HasPrefix(s, t)), true
		}
		return boolSlot(bytes.HasSuffix(s, t)), true
	case program.BuiltinToInt, program.BuiltinToUint, program.BuiltinToDouble, program.BuiltinToBool, program.BuiltinToString:
		return m.convert(b, x)
	case program.BuiltinOptOf:
		return m.some(x)
	case program.BuiltinOptOfNonZero:
		var zero bool
		switch x.tag() {
		case kindBool, kindInt, kindUint:
			zero = x.b == 0
		case kindDouble:
			zero = x.double() == 0
		case kindStr, kindListMem, kindListBuilt, kindMapMem, kindMapBuilt:
			zero = x.a() == 0
		}
		if zero {
			return noneSlot, true
		}
		return m.some(x)
	case program.BuiltinHasValue:
		return boolSlot(x.somes() > 0), true
	case program.BuiltinValue:
		if x.somes() == 0 {
			return errSlot(program.ErrorNoneDereference), true
		}
		return x.withSomes(x.somes() - 1), true
	case program.BuiltinCharAt:
		s, i := m.text(x, &b0), int64(args[1].b)
		if i < 0 || i > int64(runeCount(s)) {
			return outOfRange(i), true
		}
		start := byteOf(s, i)
		end := start + byteOf(s[start:], 1)
		if !m.out(uint64(end - start)) {
			return slot{}, false
		}
		return slice(x, start, end), true
	case program.BuiltinIndexOf, program.BuiltinIndexOfFrom, program.BuiltinLastIndexOf, program.BuiltinLastIndexOfFrom:
		s, sub := m.text(x, &b0), m.text(args[1], &b1)
		switch b {
		case program.BuiltinIndexOf:
			return indexOf(s, sub, 0), true
		case program.BuiltinIndexOfFrom:
			return indexOf(s, sub, int64(args[2].b)), true
		case program.BuiltinLastIndexOf:
			switch {
			case len(sub) == 0:
				return intSlot(int64(runeCount(s))), true
			case len(s) < len(sub): // cel-go compares lengths in bytes here
				return intSlot(-1), true
			}
			return lastIndexOf(s, sub, int64(runeCount(s))-1), true
		}
		return lastIndexOf(s, sub, int64(args[2].b)), true
	case program.BuiltinLowerAscii, program.BuiltinUpperAscii:
		n := int(x.a())
		if !m.out(uint64(n)) || !m.fail(m.free(n)) {
			return slot{}, false
		}
		to := m.buf[m.top : m.top+n]
		copy(to, m.text(x, &b0))
		for i, c := range to {
			switch {
			case b == program.BuiltinUpperAscii && 'a' <= c && c <= 'z':
				to[i] = c - 'a' + 'A'
			case b == program.BuiltinLowerAscii && 'A' <= c && c <= 'Z':
				to[i] = c - 'A' + 'a'
			}
		}
		return m.commitString(n), true
	case program.BuiltinTrim:
		s := m.text(x, &b0)
		start, end := 0, len(s)
		for start < end {
			r, n := utf8.DecodeRune(s[start:end])
			if !isSpace(r) {
				break
			}
			start += n
		}
		for start < end {
			r, n := utf8.DecodeLastRune(s[start:end])
			if !isSpace(r) {
				break
			}
			end -= n
		}
		if !m.out(uint64(end - start)) {
			return slot{}, false
		}
		return slice(x, start, end), true
	case program.BuiltinReplace, program.BuiltinReplaceN:
		// A negative count replaces every match, as Go's strings.Replace.
		limit := -1
		if b == program.BuiltinReplaceN && int64(args[3].b) >= 0 {
			limit = int(min(int64(args[3].b), math.MaxInt32))
		}
		s, old, nw := m.text(x, &b0), m.text(args[1], &b1), m.text(args[2], &b2)
		k := 0
		for f := newSearch(s, old); k != limit && f.apart() >= 0; {
			k++
		}
		size := uint64(len(s)-k*len(old)) + uint64(k)*uint64(len(nw))
		n := int(size)
		if !m.out(size) || !m.fail(m.free(n)) {
			return slot{}, false
		}
		s, old, nw = m.text(x, &b0), m.text(args[1], &b1), m.text(args[2], &b2)
		to := m.buf[m.top:m.top]
		last := 0
		f := newSearch(s, old)
		for range k {
			at := f.apart()
			to = append(to, s[last:at]...)
			to = append(to, nw...)
			last = at + len(old)
		}
		to = append(to, s[last:]...)
		return m.commitString(n), true
	case program.BuiltinSplit, program.BuiltinSplitN:
		n := int64(-1)
		if b == program.BuiltinSplitN {
			n = int64(args[2].b)
		}
		return m.split(x, args[1], n)
	case program.BuiltinSubstring, program.BuiltinSubstringRange:
		s := m.text(x, &b0)
		n := int64(runeCount(s))
		start, end := int64(args[1].b), n
		if b == program.BuiltinSubstringRange {
			end = int64(args[2].b)
			if start > end {
				e := uint64(min(max(end, -(1<<47)), 1<<47-1)) & (1<<48 - 1)
				return errAt(program.ErrorSubstringRange, uint16(e>>32), uint32(e), uint64(start)), true
			}
		}
		for _, i := range [2]int64{start, end} {
			if i < 0 || i > n {
				return outOfRange(i), true
			}
		}
		from, to := byteOf(s, start), byteOf(s, end)
		if !m.out(uint64(to - from)) {
			return slot{}, false
		}
		return slice(x, from, to), true
	case program.BuiltinJoin, program.BuiltinJoinSep:
		sep, hasSep := slot{}, b == program.BuiltinJoinSep
		if hasSep {
			sep = args[1]
		}
		return m.join(x, sep, hasSep)
	case program.BuiltinQuote:
		s := m.text(x, &b0)
		n := 2
		for i := 0; i < len(s); {
			r, k := utf8.DecodeRune(s[i:])
			if escape(r) != 0 {
				n += 2
			} else {
				n += k
			}
			i += k
		}
		if !m.out(uint64(n)) || !m.fail(m.free(n)) {
			return slot{}, false
		}
		s = m.text(x, &b0)
		to := append(m.buf[m.top:m.top], '"')
		for i := 0; i < len(s); {
			r, k := utf8.DecodeRune(s[i:])
			if e := escape(r); e != 0 {
				to = append(to, '\\', e)
			} else {
				to = append(to, s[i:i+k]...)
			}
			i += k
		}
		to = append(to, '"')
		return m.commitString(n), true
	}
	panic("lazeprogram: no builtin " + b.String())
}

// strArgs is how many arguments of each string builtin, its first, are strings. The rest are ints.
var strArgs = [program.BuiltinQuote + 1]uint8{
	program.BuiltinContains: 2, program.BuiltinStartsWith: 2, program.BuiltinEndsWith: 2, program.BuiltinCharAt: 1,
	program.BuiltinIndexOf: 2, program.BuiltinIndexOfFrom: 2, program.BuiltinLastIndexOf: 2, program.BuiltinLastIndexOfFrom: 2,
	program.BuiltinLowerAscii: 1, program.BuiltinUpperAscii: 1, program.BuiltinReplace: 3, program.BuiltinReplaceN: 3,
	program.BuiltinSplit: 2, program.BuiltinSplitN: 2, program.BuiltinSubstring: 1, program.BuiltinSubstringRange: 1,
	program.BuiltinTrim: 1, program.BuiltinQuote: 1,
}

// commitString adds the string of n bytes written above the built values, after m.free(n), to
// them.
func (m *machine) commitString(n int) slot {
	start := m.top
	m.commit(n)
	return strSlot(spaceText, uint32(start), uint32(n))
}

// convert runs the conversions int, uint, double, bool and string, as cel-go's ConvertToType, and
// strings as spec/rules.md Numbers takes them.
func (m *machine) convert(b program.Builtin, x slot) (slot, bool) {
	fail := errAt(program.ErrorConversion, 0, uint32(b), 0)
	t := x.tag()
	var (
		s   []byte
		buf [4]byte
	)
	if t == kindStr && b != program.BuiltinToString {
		if !m.payBytes(uint64(x.a())) {
			return slot{}, false
		}
		s = m.text(x, &buf)
	}
	switch {
	case b == program.BuiltinToInt && t == kindInt, b == program.BuiltinToUint && t == kindUint,
		b == program.BuiltinToDouble && t == kindDouble, b == program.BuiltinToBool && t == kindBool,
		b == program.BuiltinToString && t == kindStr:
		return x, true
	}
	switch b {
	case program.BuiltinToInt:
		switch t {
		case kindUint:
			if x.b > math.MaxInt64 {
				return errSlot(program.ErrorIntOverflow), true
			}
			return intSlot(int64(x.b)), true
		case kindDouble:
			i, ok := checkedInt(x.double())
			if !ok {
				return errSlot(program.ErrorIntOverflow), true
			}
			return intSlot(i), true
		case kindStr:
			i, ok := parseInt(s)
			if !ok {
				return fail, true
			}
			return intSlot(i), true
		}
	case program.BuiltinToUint:
		switch t {
		case kindInt:
			if int64(x.b) < 0 {
				return errSlot(program.ErrorUintOverflow), true
			}
			return uintSlot(x.b), true
		case kindDouble:
			u, ok := checkedUint(x.double())
			if !ok {
				return errSlot(program.ErrorUintOverflow), true
			}
			return uintSlot(u), true
		case kindStr:
			u, ok := parseUint(s)
			if !ok {
				return fail, true
			}
			return uintSlot(u), true
		}
	case program.BuiltinToDouble:
		switch t {
		case kindInt:
			return doubleSlot(float64(int64(x.b))), true
		case kindUint:
			return doubleSlot(float64(x.b)), true
		case kindStr:
			d, ok := parseDouble(s)
			if !ok {
				return fail, true
			}
			return doubleSlot(d), true
		}
	case program.BuiltinToBool:
		if t == kindStr {
			switch string(s) {
			case "1", "t", "T", "TRUE", "true", "True":
				return boolSlot(true), true
			case "0", "f", "F", "FALSE", "false", "False":
				return boolSlot(false), true
			}
			return fail, true
		}
	case program.BuiltinToString:
		var digits [32]byte
		var d []byte
		switch t {
		case kindInt:
			d = strconv.AppendInt(digits[:0], int64(x.b), 10)
		case kindUint:
			d = strconv.AppendUint(digits[:0], x.b, 10)
		case kindBool:
			d = strconv.AppendBool(digits[:0], x.b != 0)
		case kindDouble:
			d = strconv.AppendFloat(digits[:0], x.double(), 'g', -1, 64)
		default:
			panic("lazeprogram: a string of a value that has none")
		}
		if !m.out(uint64(len(d))) || !m.fail(m.free(len(d))) {
			return slot{}, false
		}
		copy(m.buf[m.top:], d)
		return m.commitString(len(d)), true
	}
	panic("lazeprogram: " + b.String() + " of a value of another type")
}

// parseInt parses an int as spec/rules.md Numbers takes it: [+-]?[0-9]+ in range.
func parseInt(s []byte) (int64, bool) {
	neg := len(s) > 0 && s[0] == '-'
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	u, ok := parseUint(s)
	switch {
	case !ok, neg && u > 1<<63, !neg && u > math.MaxInt64:
		return 0, false
	case neg:
		return int64(-u), true
	}
	return int64(u), true
}

// parseUint parses a uint as spec/rules.md Numbers takes it: [0-9]+ in range.
func parseUint(s []byte) (uint64, bool) {
	var u uint64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		hi, lo := bits.Mul64(u, 10)
		var carry uint64
		if u, carry = bits.Add64(lo, uint64(c-'0'), 0); hi != 0 || carry != 0 {
			return 0, false
		}
	}
	return u, len(s) > 0
}

// parseDouble parses a double as spec/rules.md Numbers takes it: a decimal, rounded to nearest
// even, or inf, infinity or nan, failing on overflow.
func parseDouble(s []byte) (float64, bool) {
	body, sign := s, 1
	if len(body) > 0 && (body[0] == '+' || body[0] == '-') {
		body = body[1:]
		if s[0] == '-' {
			sign = -1
		}
	}
	switch {
	case equalFold(body, "inf"), equalFold(body, "infinity"):
		return math.Inf(sign), true
	case equalFold(s, "nan"):
		return math.NaN(), true
	}
	i := 0
	digits := func() int {
		start := i
		for i < len(body) && '0' <= body[i] && body[i] <= '9' {
			i++
		}
		return i - start
	}
	n := digits()
	if i < len(body) && body[i] == '.' {
		i++
		n += digits()
	}
	if n == 0 {
		return 0, false
	}
	if i < len(body) && (body[i] == 'e' || body[i] == 'E') {
		i++
		if i < len(body) && (body[i] == '+' || body[i] == '-') {
			i++
		}
		if digits() == 0 {
			return 0, false
		}
	}
	if i != len(body) {
		return 0, false
	}
	d := jsonnum.ParseFloat(s, 64)
	return d, !math.IsInf(d, 0)
}

// equalFold reports whether s is t, an ASCII lower case word, in any case.
func equalFold(s []byte, t string) bool {
	if len(s) != len(t) {
		return false
	}
	for i := range len(s) {
		if s[i]|0x20 != t[i] {
			return false
		}
	}
	return true
}

// split returns s.split(sep), or with n >= 0 s.split(sep, n), as Go's strings.SplitN does. The
// parts share x's storage.
func (m *machine) split(x, sep slot, n int64) (slot, bool) {
	var b0, b1 [4]byte
	s, t := m.text(x, &b0), m.text(sep, &b1)
	k, sum := 0, 0
	for p := newSplitter(s, t, n); ; {
		start, end, ok := p.next()
		if !ok {
			break
		}
		k, sum = k+1, sum+end-start
	}
	if !m.pay(uint64(k)) || !m.payBytes(uint64(sum)) || !m.alloc(8+16*uint64(k)+uint64(sum)) {
		return slot{}, false
	}
	l, ok := m.block(kindListBuilt, uint32(k), uint32(k), 1)
	if !ok {
		return slot{}, false
	}
	p := newSplitter(m.text(x, &b0), m.text(sep, &b1), n)
	for i := range k {
		start, end, _ := p.next()
		m.setSlot(int(l.b)+1+i, slice(x, start, end))
	}
	return l, true
}

// splitter yields the parts of s split by sep, at most n of them when n >= 0, as byte ranges.
type splitter struct {
	s, sep []byte
	n, i   int64 // i counts the parts from 1
	start  int
	done   bool
	f      search
}

func newSplitter(s, sep []byte, n int64) splitter {
	return splitter{s: s, sep: sep, n: n, i: 1, done: n == 0, f: newSearch(s, sep)}
}

func (p *splitter) next() (start, end int, ok bool) {
	if p.done {
		return 0, 0, false
	}
	start = p.start
	if len(p.sep) == 0 {
		// Each code point, with the rest in the last of n parts.
		if start == len(p.s) {
			p.done = true
			return 0, 0, false
		}
		end = len(p.s)
		if p.i != p.n {
			_, k := utf8.DecodeRune(p.s[start:])
			end = start + k
		}
		p.i, p.start = p.i+1, end
		return start, end, true
	}
	if p.i != p.n {
		if at := p.f.apart(); at >= 0 {
			p.i, p.start = p.i+1, at+len(p.sep)
			return start, at, true
		}
	}
	p.done = true
	return start, len(p.s), true
}

// join returns list.join(), or with hasSep list.join(sep).
func (m *machine) join(list, sep slot, hasSep bool) (slot, bool) {
	n := list.a()
	if !m.pay(uint64(n)) {
		return slot{}, false
	}
	var size uint64
	for i := range n {
		e, ok := m.item(list, i)
		if !ok {
			return slot{}, false
		}
		size += uint64(e.a())
	}
	if hasSep && n > 0 {
		size += uint64(sep.a()) * uint64(n-1)
	}
	if !m.payBytes(size) || !m.out(size) || !m.fail(m.free(int(size))) {
		return slot{}, false
	}
	to := m.buf[m.top:m.top]
	var buf [4]byte
	for i := range n {
		if i > 0 && hasSep {
			to = append(to, m.text(sep, &buf)...)
		}
		// Paid for as the lengths were added.
		var e slot
		if list.kind() == kindListMem {
			t, off := m.elem(list, i)
			e, _, _ = m.peek(list.mem(), t, off)
		} else {
			e = m.slot(int(list.b) + 1 + int(i))
		}
		to = append(to, m.text(e, &buf)...)
	}
	return m.commitString(int(size)), true
}

// slice returns bytes start to end of the string s, sharing its storage.
func slice(s slot, start, end int) slot {
	n := uint32(end - start)
	if s.b>>32 == spaceInline {
		var b, out [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(s.b))
		copy(out[:], b[start:end])
		return strSlot(spaceInline, binary.LittleEndian.Uint32(out[:]), n)
	}
	return slot{s.lo, s.b + uint64(start)}.withA(n)
}

// runeCount returns the number of code points of s, valid UTF-8.
func runeCount(s []byte) int {
	n := 0
	for _, c := range s {
		if c&0xc0 != 0x80 {
			n++
		}
	}
	return n
}

// byteOf returns the byte offset of code point i of s, or its length if s has fewer.
func byteOf(s []byte, i int64) int {
	// s is valid UTF-8, so a code point starts at each byte that does not continue one.
	for at, c := range s {
		if c&0xc0 != 0x80 {
			if i == 0 {
				return at
			}
			i--
		}
	}
	return len(s)
}

func outOfRange(i int64) slot { return errAt(program.ErrorIndexOutOfRange, 0, 0, uint64(i)) }

// escape returns the escape CEL's strings.quote writes for r after a backslash, or 0.
func escape(r rune) byte {
	switch r {
	case '\a':
		return 'a'
	case '\b':
		return 'b'
	case '\f':
		return 'f'
	case '\n':
		return 'n'
	case '\r':
		return 'r'
	case '\t':
		return 't'
	case '\v':
		return 'v'
	case '\\':
		return '\\'
	case '"':
		return '"'
	}
	return 0
}

// isSpace reports whether r has the Unicode White_Space property.
func isSpace(r rune) bool {
	switch {
	case r <= 0x20:
		return r == ' ' || '\t' <= r && r <= '\r'
	case r < 0x85:
		return false
	case r <= 0xa0:
		return r == 0x85 || r == 0xa0
	case r < 0x1680:
		return false
	case r < 0x2000:
		return r == 0x1680
	case r <= 0x200a:
		return true
	}
	return r == 0x2028 || r == 0x2029 || r == 0x202f || r == 0x205f || r == 0x3000
}

func indexOf(s, sub []byte, off int64) slot {
	if off < 0 {
		return outOfRange(off)
	}
	n := int64(runeCount(s))
	switch {
	case len(sub) == 0:
		return intSlot(min(off, n))
	case off >= n:
		return intSlot(-1)
	}
	start := byteOf(s, off)
	at := index(s[start:], sub)
	if at < 0 {
		return intSlot(-1)
	}
	return intSlot(off + int64(runeCount(s[start:start+at])))
}

func lastIndexOf(s, sub []byte, off int64) slot {
	if off < 0 {
		return outOfRange(off)
	}
	n := int64(runeCount(s))
	switch {
	case len(sub) == 0:
		return intSlot(min(off, n))
	case off >= n:
		return intSlot(-1)
	}
	last := min(off, n-int64(runeCount(sub)))
	if last < 0 {
		return intSlot(-1)
	}
	// A match that starts at or before code point last ends within s[:end].
	end := min(byteOf(s, last)+len(sub), len(s))
	for end < len(s) && !utf8.RuneStart(s[end]) {
		end--
	}
	at := lastIndex(s[:end], sub)
	if at < 0 {
		return intSlot(-1)
	}
	return intSlot(int64(runeCount(s[:at])))
}
