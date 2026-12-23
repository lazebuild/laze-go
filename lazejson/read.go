package lazejson

import (
	"io"
	"math"
	"unicode/utf8"
)

// The scanner reads the text from d.pos, checking RFC 8259 as it goes: whitespace, `,` and `:`
// placement, brackets, strings, numbers and literals. The frame stack tracks nesting, so the
// scanner keeps none of its own, except skip's counter. Every error is at the first byte that
// breaks the grammar, or at the end of the text when it ends early.

// windowSize is the size of a new window, and maxEmptyReads how many times in a row a reader may give
// no bytes and no error.
const (
	windowSize    = 1 << 14
	maxEmptyReads = 100
)

// fill reads more of the text into the window, keeping it from the least of keep, d.look and d.key on.
// It reports false at the end of the text, or if reading fails, which d.failed then says.
func (d *decoder) fill(keep uint32) bool {
	if d.src == nil {
		return false
	}
	return d.refill(min(keep, d.look, d.key))
}

// refill is fill of a text that has not ended. It moves what the window keeps to its start only when
// the window is full, and grows the window when that fills more than half of it. So each byte moves a
// bounded number of times, however little each read gives.
func (d *decoder) refill(keep uint32) bool {
	free, n := d.work.Free(), len(d.in)
	if n == len(free) {
		n = copy(free, d.in[keep-d.base:])
		d.base = keep
		if n > len(free)/2 && d.work.GrowFree(uint64(len(free))+1) {
			free = d.work.Free()
		}
	}
	d.in = free[:n]
	room := free[n:max(uint64(n), min(uint64(len(free)), maxBytes-uint64(d.base)))]
	if len(room) == 0 {
		return d.fail(codeTooLarge, nil)
	}
	for range maxEmptyReads {
		k, err := d.src.Read(room)
		d.in = free[:n+k]
		switch {
		case err == io.EOF:
			d.src = nil
			return k > 0
		case err != nil:
			return d.fail(codeRefused, err)
		case k > 0:
			return true
		}
	}
	return d.fail(codeRefused, io.ErrNoProgress)
}

// fail ends the text where it has been read to, with the fault c, and err if that is src's.
func (d *decoder) fail(c code, err error) bool {
	d.failed, d.err, d.src = fault{c, d.base + uint32(len(d.in))}, err, nil
	return false
}

// from returns the text that has been read from position at on.
func (d *decoder) from(at uint32) []byte { return d.in[at-d.base:] }

// peek skips whitespace and returns the byte at pos, or 0 at the end, which d.next keeps. No value
// or separator starts with 0, so the end and a NUL byte both fail as syntax at pos.
func (d *decoder) peek() byte {
	for {
		in := d.in
		for i := d.pos - d.base; i < uint32(len(in)); i++ {
			if c := in[i]; c > ' ' || !isSpace(c) {
				d.pos, d.next = d.base+i, c
				return c
			}
		}
		d.pos = d.base + uint32(len(in))
		if !d.fill(d.pos) {
			d.next = 0
			return 0
		}
	}
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// startsNumber reports whether c starts a number.
func startsNumber(c byte) bool { return c == '-' || isDigit(c) }

// isValue reports whether c starts a value.
func isValue(c byte) bool {
	switch c {
	case '{', '[', '"', 't', 'f', 'n':
		return true
	}
	return startsNumber(c)
}

func (d *decoder) syntax() fault { return fault{codeSyntax, d.pos} }

// lit reads word at pos. A bad literal is syntax at its start.
func (d *decoder) lit(word string) fault {
	rest := d.from(d.pos)
	for len(rest) < len(word) && d.fill(d.pos) {
		rest = d.from(d.pos)
	}
	if len(rest) < len(word) || string(rest[:len(word)]) != word {
		return d.syntax()
	}
	d.pos += uint32(len(word))
	return fault{}
}

// number reads the number at pos, returning its text and whether it is an integer literal. pos moves
// past it. A number that the window cuts is read again once it is whole.
func (d *decoder) number() ([]byte, bool, fault) {
	in := d.from(d.pos)
	end, integer, ok := numberEnd(in)
	if end == uint32(len(in)) && d.src != nil {
		in = d.wholeNumber()
		end, integer, ok = numberEnd(in)
	}
	d.pos += end
	if !ok {
		return nil, false, d.syntax()
	}
	return in[:end], integer, fault{}
}

// wholeNumber reads until the number at pos ends in the window, scanning each byte once, and returns
// the text from it on.
func (d *decoder) wholeNumber() []byte {
	for i := 0; ; {
		in := d.from(d.pos)
		for i < len(in) && (isDigit(in[i]) || in[i] == '-' || in[i] == '+' || in[i] == '.' || in[i] == 'e' || in[i] == 'E') {
			i++
		}
		if i < len(in) || !d.fill(d.pos) {
			return d.from(d.pos)
		}
	}
}

// numberEnd returns the end of the number that in starts with, `-?(0|[1-9][0-9]*)(\.[0-9]+)?` then
// `([eE][+-]?[0-9]+)?`, and whether it is an integer literal. If in starts with none, it reports false,
// with the offset of the first byte that breaks the grammar.
func numberEnd(in []byte) (end uint32, integer, ok bool) {
	n, i := uint32(len(in)), uint32(0)
	if i < n && in[i] == '-' {
		i++
	}
	switch {
	case i < n && in[i] == '0':
		i++
	case i < n && in[i] >= '1' && in[i] <= '9':
		i = digits(in, i+1)
	default:
		return i, false, false
	}
	integer = true
	if i < n && in[i] == '.' {
		integer = false
		j := digits(in, i+1)
		if j == i+1 {
			return j, false, false
		}
		i = j
	}
	if i < n && (in[i] == 'e' || in[i] == 'E') {
		integer = false
		i++
		if i < n && (in[i] == '+' || in[i] == '-') {
			i++
		}
		j := digits(in, i)
		if j == i {
			return j, false, false
		}
		i = j
	}
	return i, integer, true
}

func digits(in []byte, i uint32) uint32 {
	for i < uint32(len(in)) && isDigit(in[i]) {
		i++
	}
	return i
}

// unquote reads the string whose `"` is at at, writing its body unescaped to dst, which holds at
// least its raw length, or only checking it when dst is nil. It returns the offset after the
// closing `"` and the unescaped length, so far on failure. One pass copies, checks UTF-8 and undoes
// escapes. bad_utf8 is held until the closing quote, so a syntax error anywhere in the string is
// reported first. An unescaped length past max is too_large where it passes. Each iteration
// consumes a byte.
func unquote(in []byte, at uint32, dst []byte, max uint32) (end, n uint32, e fault) {
	i, bad := at+1, false
	for range uint32(len(in)) - at {
		plain, ascii := plainRun(in[i:])
		run := uint32(plain)
		s := in[i : i+run]
		bad = bad || !ascii && !utf8.Valid(s)
		if uint64(n)+uint64(run) > uint64(max) {
			return 0, n, fault{codeTooLarge, at}
		}
		if dst != nil {
			copy(dst[n:], s)
		}
		n += run
		i += run
		switch {
		case i < uint32(len(in)) && in[i] == '"' && bad:
			return 0, n, fault{codeBadUTF8, at}
		case i < uint32(len(in)) && in[i] == '"':
			return i + 1, n, fault{}
		case i == uint32(len(in)) || in[i] != '\\':
			return 0, n, fault{codeSyntax, i}
		}
		var r rune
		if r, i, e = escape(in, i); !e.Ok() {
			return 0, n, e
		}
		if r < 0 {
			bad = true
			continue
		}
		size := uint32(utf8.RuneLen(r))
		if uint64(n)+uint64(size) > uint64(max) {
			return 0, n, fault{codeTooLarge, at}
		}
		if dst != nil {
			utf8.EncodeRune(dst[n:], r)
		}
		n += size
	}
	panic("laze: string read no byte")
}

// unquote is unquote of the string whose `"` is at the position at, in the window.
func (d *decoder) unquote(at uint32, dst []byte, max uint32) (end, n uint32, e fault) {
	end, n, e = unquote(d.in, at-d.base, dst, max)
	e.Offset += d.base
	return d.base + end, n, e
}

// closeQuote returns the offset of the `"` closing the string whose body starts at i, stepping
// over escapes. If in ends first it reports false, with the offset to go on from when there is more.
func closeQuote(in []byte, i uint32) (uint32, bool) {
	for i < uint32(len(in)) {
		run, _ := plainRun(in[i:])
		i += uint32(run)
		switch {
		case i == uint32(len(in)):
		case in[i] == '"':
			return i, true
		case in[i] != '\\':
			i++
		case i+1 == uint32(len(in)):
			return i, false
		default:
			i += 2
		}
	}
	return i, false
}

// stringEnd reads until the string whose `"` is at at ends in the window, scanning each byte once from
// i on, and returns the position of its closing `"`. It reports false if the text ends first.
func (d *decoder) stringEnd(at, i uint32) (uint32, bool) {
	for {
		end, ok := closeQuote(d.in, i-d.base)
		if i = d.base + end; ok || !d.fill(at) {
			return i, ok
		}
	}
}

// skipString reads the string at pos, checking it.
func (d *decoder) skipString() fault {
	at := d.pos
	if d.src != nil {
		d.stringEnd(at, at+1)
	}
	end, _, e := d.unquote(at, nil, math.MaxUint32)
	if e.Ok() {
		d.pos = end
	}
	return e
}

// text reads the string at pos. It reads in place when the string has no escapes, and the window
// keeps it until drop. Otherwise it unescapes into a top item reserved at its raw length, which
// unescaping never exceeds, or at its unescaped length when the raw one doesn't fit.
func (d *decoder) text() (text, fault) {
	at := d.pos
	body := d.from(at + 1)
	run, ascii := plainRun(body)
	if run == len(body) {
		d.stringEnd(at, at+1+uint32(run))
		body = d.from(at + 1)
		run, ascii = plainRun(body)
	}
	if run < len(body) && body[run] == '"' && (ascii || utf8.Valid(body[:run])) {
		d.pos, d.key = at+uint32(run)+2, at+1
		return text{start: at + 1, n: uint32(run)}, fault{}
	}
	end, ok := d.stringEnd(at, at+1+uint32(run))
	if !ok {
		_, _, e := d.unquote(at, nil, math.MaxUint32)
		if e.Ok() {
			panic("laze: an unterminated string read")
		}
		return text{}, e
	}
	pop, room := d.a.TopLen(), end-at-1
	w, ok := d.a.PushTop(room)
	if !ok {
		_, n, e := d.unquote(at, nil, math.MaxUint32)
		if e.Code == codeSyntax {
			return text{}, e
		}
		if w, e = d.push(n, at); !e.Ok() {
			return text{}, e
		}
		room = n
	}
	next, n, e := d.unquote(at, d.a.TopAt(w)[:room], math.MaxUint32)
	if !e.Ok() {
		return text{}, e
	}
	d.pos = next
	return text{top: true, start: w, n: n, pop: pop}, fault{}
}

// skip reads the value at pos, checking every byte as decoding does, inside a value at level open.
// It is a loop with a depth counter. Each array or object is a level, so one past level 64 fails
// depth_limit. A tagged variant at level 64 has its members in a payload at level 65, so open may
// be past the limit. objects has a bit per open container, 1 for an object. The depth stays at most
// maxDepth, so 64 bits hold them. Every iteration reads a value.
func (d *decoder) skip(open uint32) fault {
	var depth uint32
	var objects uint64
	for i := uint32(0); i <= d.pos; i++ {
		switch c := d.peek(); c {
		case '{', '[':
			if open+depth >= maxDepth {
				return fault{codeDepthLimit, d.pos}
			}
			obj, closer := c == '{', byte(']')
			if obj {
				closer = '}'
			}
			d.pos++
			depth++
			objects <<= 1
			if obj {
				objects |= 1
			}
			if d.peek() != closer {
				if obj {
					if e := d.skipKey(); !e.Ok() {
						return e
					}
				}
				continue
			}
			d.pos++
			depth--
			objects >>= 1
		case '"':
			if e := d.skipString(); !e.Ok() {
				return e
			}
		case 't':
			if e := d.lit("true"); !e.Ok() {
				return e
			}
		case 'f':
			if e := d.lit("false"); !e.Ok() {
				return e
			}
		case 'n':
			if e := d.lit("null"); !e.Ok() {
				return e
			}
		default:
			if _, _, e := d.number(); !e.Ok() {
				return e
			}
		}
		var e fault
		if depth, objects, e = d.skipAfter(depth, objects); !e.Ok() || depth == 0 {
			return e
		}
	}
	panic("laze: skip read no value")
}

// skipAfter reads what follows a value inside depth containers: the closes up to a `,`, and the
// next key if that container is an object. It returns the containers still open.
func (d *decoder) skipAfter(depth uint32, objects uint64) (uint32, uint64, fault) {
	for depth > 0 {
		obj := objects&1 == 1
		switch c := d.peek(); {
		case c == ',':
			d.pos++
			if obj {
				return depth, objects, d.skipKey()
			}
			return depth, objects, fault{}
		case c == '}' && obj, c == ']' && !obj:
			d.pos++
			depth--
			objects >>= 1
		default:
			return 0, 0, d.syntax()
		}
	}
	return 0, 0, fault{}
}

// skipKey reads a member's key and its `:`.
func (d *decoder) skipKey() fault {
	if d.peek() != '"' {
		return d.syntax()
	}
	if e := d.skipString(); !e.Ok() {
		return e
	}
	if d.peek() != ':' {
		return d.syntax()
	}
	d.pos++
	return fault{}
}

// mismatch returns wrong_type at the value at pos once it is skipped inside a value at level open,
// so a syntax error inside it is reported first. It returns syntax if no value starts there.
func (d *decoder) mismatch(open uint32) fault {
	c := d.peek()
	at := d.pos
	if !isValue(c) {
		return d.syntax()
	}
	if e := d.skip(open); !e.Ok() {
		return e
	}
	return fault{codeWrongType, at}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
