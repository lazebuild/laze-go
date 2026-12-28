package lazejson

import (
	"math"
	"unicode/utf8"

	"laze.build/laze/internal/codec"
)

// The scanner reads the text from pos, checking RFC 8259 as it goes: whitespace, `,` and `:`
// placement, brackets, strings, numbers and literals. The frame stack tracks nesting, so the
// scanner keeps none of its own, except skip's counter. Every error is at the first byte that
// breaks the grammar, or at the end of the text when it ends early.

// peek skips whitespace and returns the byte at pos, or 0 at the end, which d.next keeps. No value
// or separator starts with 0, so the end and a NUL byte both fail as syntax at pos.
func (d *decoder) peek() byte {
	for {
		in := d.In
		for i := d.Pos - d.Base; i < uint32(len(in)); i++ {
			if c := in[i]; c > ' ' || !isSpace(c) {
				d.Pos, d.next = d.Base+i, c
				return c
			}
		}
		d.Pos = d.Base + uint32(len(in))
		if !d.Fill(d.Pos) {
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

func (d *decoder) syntax() codec.Fault { return codec.Syntax.At(d.Pos) }

// lit reads word at pos. A bad literal is syntax at its start.
func (d *decoder) lit(word string) codec.Fault {
	rest := d.From(d.Pos)
	for len(rest) < len(word) && d.Fill(d.Pos) {
		rest = d.From(d.Pos)
	}
	if len(rest) < len(word) || string(rest[:len(word)]) != word {
		return d.syntax()
	}
	d.Pos += uint32(len(word))
	return codec.Fault{}
}

// number reads the number at pos, returning its text and whether it is an integer literal. pos moves
// past it. A number that the window cuts is read again once it is whole.
func (d *decoder) number() ([]byte, bool, codec.Fault) {
	in := d.From(d.Pos)
	end, integer, ok := numberEnd(in)
	if end == uint32(len(in)) && d.Reading() {
		in = d.wholeNumber()
		end, integer, ok = numberEnd(in)
	}
	d.Pos += end
	if !ok {
		return nil, false, d.syntax()
	}
	return in[:end], integer, codec.Fault{}
}

// wholeNumber reads until the number at pos ends in the window, scanning each byte once, and returns
// the text from it on.
func (d *decoder) wholeNumber() []byte {
	for i := 0; ; {
		in := d.From(d.Pos)
		for i < len(in) && (isDigit(in[i]) || in[i] == '-' || in[i] == '+' || in[i] == '.' || in[i] == 'e' || in[i] == 'E') {
			i++
		}
		if i < len(in) || !d.Fill(d.Pos) {
			return d.From(d.Pos)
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
func unquote(in []byte, at uint32, dst []byte, max uint32) (end, n uint32, e codec.Fault) {
	i, bad := at+1, false
	for range uint32(len(in)) - at {
		plain, ascii := plainRun(in[i:])
		run := uint32(plain)
		s := in[i : i+run]
		bad = bad || !ascii && !codec.ValidUTF8(s)
		if uint64(n)+uint64(run) > uint64(max) {
			return 0, n, codec.TooLarge.At(at)
		}
		if dst != nil {
			copy(dst[n:], s)
		}
		n += run
		i += run
		switch {
		case i < uint32(len(in)) && in[i] == '"' && bad:
			return 0, n, codec.BadUTF8.At(at)
		case i < uint32(len(in)) && in[i] == '"':
			return i + 1, n, codec.Fault{}
		case i == uint32(len(in)) || in[i] != '\\':
			return 0, n, codec.Syntax.At(i)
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
			return 0, n, codec.TooLarge.At(at)
		}
		if dst != nil {
			utf8.EncodeRune(dst[n:], r)
		}
		n += size
	}
	panic("laze: string read no byte")
}

// unquote is unquote of the string whose `"` is at the position at, in the window.
func (d *decoder) unquote(at uint32, dst []byte, max uint32) (end, n uint32, e codec.Fault) {
	end, n, e = unquote(d.In, at-d.Base, dst, max)
	e.Offset += d.Base
	return d.Base + end, n, e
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
		end, ok := closeQuote(d.In, i-d.Base)
		if i = d.Base + end; ok || !d.Fill(at) {
			return i, ok
		}
	}
}

// skipString reads the string at pos, checking it.
func (d *decoder) skipString() codec.Fault {
	at := d.Pos
	if d.Reading() {
		d.stringEnd(at, at+1)
	}
	end, _, e := d.unquote(at, nil, math.MaxUint32)
	if e.Ok() {
		d.Pos = end
	}
	return e
}

// text reads the string at pos. It reads in place when the string has no escapes, and the window
// keeps it until drop. Otherwise it unescapes into a top item reserved at its raw length, which
// unescaping never exceeds, or at its unescaped length when the raw one doesn't fit.
func (d *decoder) text() (codec.Text, codec.Fault) {
	at := d.Pos
	body := d.From(at + 1)
	run, ascii := plainRun(body)
	if run == len(body) {
		d.stringEnd(at, at+1+uint32(run))
		body = d.From(at + 1)
		run, ascii = plainRun(body)
	}
	if run < len(body) && body[run] == '"' && (ascii || codec.ValidUTF8(body[:run])) {
		d.Pos, d.Key = at+uint32(run)+2, at+1
		return codec.Text{Start: at + 1, N: uint32(run)}, codec.Fault{}
	}
	end, ok := d.stringEnd(at, at+1+uint32(run))
	if !ok {
		_, _, e := d.unquote(at, nil, math.MaxUint32)
		if e.Ok() {
			panic("laze: an unterminated string read")
		}
		return codec.Text{}, e
	}
	pop, room := d.A.TopLen(), end-at-1
	w, ok := d.A.PushTop(room)
	if !ok {
		_, n, e := d.unquote(at, nil, math.MaxUint32)
		if e.Code == codec.Syntax {
			return codec.Text{}, e
		}
		if w, e = d.Push(n, at); !e.Ok() {
			return codec.Text{}, e
		}
		room = n
	}
	next, n, e := d.unquote(at, d.A.TopAt(w)[:room], math.MaxUint32)
	if !e.Ok() {
		return codec.Text{}, e
	}
	d.Pos = next
	return codec.Text{Top: true, Start: w, N: n, Pop: pop}, codec.Fault{}
}

// skip reads the value at pos, checking every byte as decoding does, inside a value at level open.
// It is a loop with a depth counter. Each array or object is a level, so one past level 64 fails
// depth_limit. A tagged variant at level 64 has its members in a payload at level 65, so open may
// be past the limit. objects has a bit per open container, 1 for an object. The depth stays at most
// codec.MaxDepth, so 64 bits hold them. Every iteration reads a value.
func (d *decoder) skip(open uint32) codec.Fault {
	var depth uint32
	var objects uint64
	for i := uint32(0); i <= d.Pos; i++ {
		switch c := d.peek(); c {
		case '{', '[':
			if open+depth >= codec.MaxDepth {
				return codec.DepthLimit.At(d.Pos)
			}
			obj, closer := c == '{', byte(']')
			if obj {
				closer = '}'
			}
			d.Pos++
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
			d.Pos++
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
		var e codec.Fault
		if depth, objects, e = d.skipAfter(depth, objects); !e.Ok() || depth == 0 {
			return e
		}
	}
	panic("laze: skip read no value")
}

// skipAfter reads what follows a value inside depth containers: the closes up to a `,`, and the
// next key if that container is an object. It returns the containers still open.
func (d *decoder) skipAfter(depth uint32, objects uint64) (uint32, uint64, codec.Fault) {
	for depth > 0 {
		obj := objects&1 == 1
		switch c := d.peek(); {
		case c == ',':
			d.Pos++
			if obj {
				return depth, objects, d.skipKey()
			}
			return depth, objects, codec.Fault{}
		case c == '}' && obj, c == ']' && !obj:
			d.Pos++
			depth--
			objects >>= 1
		default:
			return 0, 0, d.syntax()
		}
	}
	return 0, 0, codec.Fault{}
}

// skipKey reads a member's key and its `:`.
func (d *decoder) skipKey() codec.Fault {
	if d.peek() != '"' {
		return d.syntax()
	}
	if e := d.skipString(); !e.Ok() {
		return e
	}
	if d.peek() != ':' {
		return d.syntax()
	}
	d.Pos++
	return codec.Fault{}
}

// mismatch returns wrong_type at the value at pos once it is skipped inside a value at level open,
// so a syntax error inside it is reported first. It returns syntax if no value starts there.
func (d *decoder) mismatch(open uint32) codec.Fault {
	c := d.peek()
	at := d.Pos
	if !isValue(c) {
		return d.syntax()
	}
	if e := d.skip(open); !e.Ok() {
		return e
	}
	return codec.WrongType.At(at)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
