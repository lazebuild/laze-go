package lazejson

import (
	"unicode/utf8"

	"laze.build/laze/internal/arena"
)

// The scanner reads the text from d.pos, checking RFC 8259 as it goes: whitespace, `,` and `:`
// placement, brackets, strings, numbers and literals. The frame stack tracks nesting, so the
// scanner keeps none of its own, except skip's counter. Every error is at the first byte that
// breaks the grammar, or at the end of the text when it ends early.

// peek skips whitespace and returns the byte at pos, or 0 at the end. No value or separator starts with 0,
// so the end and a NUL byte both fail as syntax at pos. The common case is kept small enough to inline.
func (d *input) peek() (c byte) {
	if d.pos < uint32(len(d.in)) {
		c = d.in[d.pos]
	}
	if c > ' ' {
		return
	}
	return d.space()
}

func (d *input) space() byte {
	for {
		in := d.in
		for i := d.pos; i < uint32(len(in)); i++ {
			if c := in[i]; c > ' ' || !isSpace(c) {
				d.pos = i
				return c
			}
		}
		if d.pos = uint32(len(in)); !d.fill() {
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

func (d *decoder) syntax() fault { return fault{codeSyntax, d.here()} }

// lit reads word at pos. A bad literal is syntax at its start.
func (d *decoder) lit(word string) fault {
	at := d.here()
	for {
		in := d.in[d.pos:]
		n := min(len(in), len(word))
		if string(in[:n]) != word[:n] {
			return fault{codeSyntax, at}
		}
		d.pos += uint32(n)
		if word = word[n:]; word == "" {
			return fault{}
		}
		if !d.fill() {
			return fault{codeSyntax, at}
		}
	}
}

// number reads the number at pos, `-?(0|[1-9][0-9]*)(\.[0-9]+)?` then `([eE][+-]?[0-9]+)?`, returning its
// text, until the next read, and whether it is an integer literal. A fault is at the first byte that breaks
// the grammar. Each turn of the loop reads digits, or what starts the next part: a sign, a point or an e.
func (d *decoder) number() (x []byte, integer bool, e fault) {
	const whole, fraction, exponent = 0, 1, 2
	in, part, sign := d.in[d.pos:], whole, true
	i, digits := 0, 0 // digits is where those of the part start
	for {
		for i < len(in) && isDigit(in[i]) {
			i++
		}
		if part == whole && i > digits+1 && in[digits] == '0' {
			i = digits + 1
			break
		}
		if i == len(in) {
			more := d.fill()
			// What was read may have moved, also if there is no more.
			if in = d.in[d.pos:]; more {
				continue
			}
		}
		var c byte
		if i < len(in) {
			c = in[i]
		}
		if none := i == digits; none && sign && (c == '-' || c == '+' && part == exponent) {
			sign = false
		} else if !none && part == whole && c == '.' {
			part, sign = fraction, false
		} else if !none && part < exponent && (c == 'e' || c == 'E') {
			part, sign = exponent, true
		} else {
			break
		}
		i++
		digits = i
	}
	if i >= len(d.window) {
		// Only a look ahead has more, and what fits doesn't depend on it.
		return nil, false, fault{codeTooLarge, d.here()}
	}
	d.pos += uint32(i)
	if i == digits {
		return nil, false, d.syntax()
	}
	return in[:i], part == whole, fault{}
}

// unquote reads the string at pos, a piece of the text at a time, checks UTF-8 and undoes escapes. With keep it
// adds what the string holds to the values, and returns its offset and length there. bad_utf8 is held until
// the closing quote, so a syntax error anywhere in the string is reported first. A string that is too long, or
// that the arena has no room for, is too_large where it passes that.
func (d *decoder) unquote(keep bool) (p, n uint32, e fault) {
	at, bad, ended := d.here(), false, false
	d.pos++
	p = d.a.Len()
	to := d.room(p)
	for {
		in := d.in[d.pos:]
		run, ascii := plainRun(in)
		more := run == len(in)
		if more && !ascii {
			run -= cutRune(in)
		}
		bad = bad || !ascii && !utf8.Valid(in[:run])
		if keep {
			if run > len(to)-int(n) {
				return 0, 0, fault{codeTooLarge, at}
			}
			n += uint32(copy(to[n:], in[:run]))
		}
		d.pos += uint32(run)
		switch {
		case more && ended:
			return 0, 0, fault{codeSyntax, d.base + uint32(len(d.in))}
		case more:
		case in[run] == '"':
			if bad {
				return 0, 0, fault{codeBadUTF8, at}
			}
			d.pos++
			if keep {
				d.a.SetLen(p + n)
			}
			return p, n, fault{}
		case in[run] != '\\':
			return 0, 0, d.syntax()
		default:
			r, size, cut := escape(in[run:])
			if more = cut && !ended; more {
				break
			}
			if r == badEscape {
				return 0, 0, fault{codeSyntax, d.here() + min(size, 2)}
			}
			d.pos += size
			if bad = bad || r == loneSurrogate; !bad && keep {
				if utf8.RuneLen(r) > len(to)-int(n) {
					return 0, 0, fault{codeTooLarge, at}
				}
				n += uint32(utf8.EncodeRune(to[n:], r))
			}
		}
		if !more {
			continue
		}
		if !keep {
			ended = !d.fill()
			continue
		}
		d.a.SetLen(p + n)
		ended = !d.fill()
		if end := d.a.Len(); end != p+n {
			// The reader added values, and the string goes on after them.
			to = d.room(end)
			if int(n) > len(to) {
				return 0, 0, fault{codeTooLarge, at}
			}
			copy(to, d.buf[p:p+n])
			p = end
		}
		to = d.room(p)
	}
}

// room returns the bytes from p, the end of the values, that a string may take.
func (d *decoder) room(p uint32) []byte {
	return d.buf[p:min(uint64(d.a.End()), uint64(p)+arena.MaxListBytes)]
}

// text reads the string at pos, for until the next read. It stays in the text if in has it whole and without
// escapes, and goes to the end of the values if not, until place or drop. Either way they have to have room for
// it, so what fits doesn't depend on how the text was read.
func (d *decoder) text() (text, fault) {
	body := d.in[d.pos+1:]
	run, ascii := plainRun(body)
	if run < len(body) && body[run] == '"' && (ascii || utf8.Valid(body[:run])) {
		if uint32(run) > min(d.a.End()-d.a.Len(), arena.MaxListBytes) {
			return text{}, fault{codeTooLarge, d.here()}
		}
		d.pos += uint32(run) + 2
		return text{b: body[:run]}, fault{}
	}
	p, n, e := d.unquote(true)
	return text{d.buf[p : p+n], p}, e
}

// skip reads the value at pos, checking every byte as decoding does, inside a value at level open.
// It is a loop with a depth counter. Each array or object is a level, so one past level 64 fails
// depth_limit. A tagged variant at level 64 has its members in a payload at level 65, so open may
// be past the limit. objects has a bit per open container, 1 for an object. The depth stays at most
// maxDepth, so 64 bits hold them. Every iteration reads a value.
func (d *decoder) skip(open uint32) fault {
	var depth uint32
	var objects uint64
	for i := uint32(0); i <= d.here(); i++ {
		switch c := d.peek(); c {
		case '{', '[':
			if open+depth >= maxDepth {
				return fault{codeDepthLimit, d.here()}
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
			if _, _, e := d.unquote(false); !e.Ok() {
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
	if _, _, e := d.unquote(false); !e.Ok() {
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
	at := d.here()
	if !isValue(c) {
		return d.syntax()
	}
	if e := d.skip(open); !e.Ok() {
		return e
	}
	return fault{codeWrongType, at}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
