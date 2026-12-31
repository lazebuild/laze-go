package lazejson

import (
	"unicode/utf8"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
)

// The scanner reads the text from d.pos, checking RFC 8259 as it goes: whitespace, `,` and `:`
// placement, brackets, strings, numbers and literals. Every error is at the first byte that
// breaks the grammar, or at the end of the text when it ends early.
//
// It reads what the window has, and never waits. A string and a number that the window cuts
// keep how far they were read, so the next piece of the text goes on from there.

// peek skips whitespace and returns the byte at pos, or 0 where the window ends. No value or separator starts
// with 0, so the end of the text and a NUL byte both fail as syntax at pos. The common case is kept small enough
// to inline.
func (d *Decoder) peek() (c byte) {
	if d.pos < uint32(len(d.in)) {
		c = d.in[d.pos]
	}
	if c > ' ' {
		return
	}
	return d.space()
}

// space is peek at whitespace. It is not inlined, so that peek is.
//
//go:noinline
func (d *Decoder) space() byte {
	in := d.in
	for i := d.pos; i < uint32(len(in)); i++ {
		if c := in[i]; c > ' ' || !isSpace(c) {
			d.pos = i
			return c
		}
	}
	d.pos = uint32(len(in))
	return 0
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

func (d *Decoder) syntax() fault { return fault{codeSyntax, d.here()} }

// literals are the literals by their first byte.
var literals = [256]string{'t': "true", 'f': "false", 'n': "null"}

// lit reads word at pos, which the window has all of unless the text ends in it. A bad literal is syntax at
// its start.
func (d *Decoder) lit(word string) fault {
	if in := d.in[d.pos:]; len(in) < len(word) || string(in[:len(word)]) != word {
		return d.syntax()
	}
	d.pos += uint32(len(word))
	return fault{}
}

// numeral is how far the number at pos is read: n bytes, of which the digits of its last part start at digits.
type numeral struct {
	n, digits uint32
	part      uint8 // the whole part, the fraction or the exponent
	signed    bool  // whether no sign may be next
	done      bool  // whether the window has the number's end
}

// scan reads on in the number at pos, `-?(0|[1-9][0-9]*)(\.[0-9]+)?` then `([eE][+-]?[0-9]+)?`, from where m has it
// to. Each turn of the loop reads digits, or what starts the next part: a sign, a point or an e. A number that
// fills the window is at its end too, and number then fails.
func (d *Decoder) scan(m numeral) numeral {
	const whole, fraction, exponent = 0, 1, 2
	in := d.in[d.pos:]
	i, digits, part, signed := int(m.n), int(m.digits), m.part, m.signed
	for {
		for i < len(in) && isDigit(in[i]) {
			i++
		}
		if part == whole && i > digits+1 && in[digits] == '0' {
			i = digits + 1
			break
		}
		var c byte
		if i < len(in) {
			c = in[i]
		} else if !d.ended && len(in) < cap(d.in) {
			return numeral{uint32(i), uint32(digits), part, signed, false}
		}
		if none := i == digits; none && !signed && (c == '-' || c == '+' && part == exponent) {
			signed = true
		} else if !none && part == whole && c == '.' {
			part, signed = fraction, true
		} else if !none && part < exponent && (c == 'e' || c == 'E') {
			part, signed = exponent, false
		} else {
			break
		}
		i++
		digits = i
	}
	return numeral{uint32(i), uint32(digits), part, signed, true}
}

// number returns the text of the number at pos, which scan read to its end, until the next piece of the text,
// and whether it is an integer literal. A fault is at the first byte that breaks the grammar.
func (d *Decoder) number() (x []byte, integer bool, e fault) {
	m := d.num
	d.num = numeral{}
	if int(m.n) >= cap(d.in) {
		return nil, false, fault{codeTooLarge, d.here()}
	}
	x = d.in[d.pos:][:m.n]
	d.pos += m.n
	if m.n == m.digits {
		return nil, false, d.syntax()
	}
	return x, m.part == 0, fault{}
}

// quoted is the string that the window ended in. The values have n bytes of it at p, if they keep it.
type quoted struct {
	open bool
	keep bool   // whether the values get what it holds
	bad  bool   // whether it is not UTF-8
	at   uint32 // the offset of its opening quote
	p, n uint32
	t, s uint32 // the node and the place of the value that it is for
}

// quote reads the string at pos, for the value of node n at s, or for a key or skipped JSON. It stays in the
// text if the window has it whole and without escapes, and goes to the end of the values if not, until place
// or drop. Either way they have to have room for it, so what fits doesn't depend on how the text was cut.
// base64 is always decoded in the values. Once the string is read, strung takes it.
func (d *Decoder) quote(n node, s uint32) fault {
	keep := !d.skip.on
	if keep && (d.phase == phKey || n.Kind() != offsets.KindList) {
		body := d.in[d.pos+1:]
		run, ascii := plainRun(body)
		if run < len(body) && body[run] == '"' && (ascii || utf8.Valid(body[:run])) {
			if uint32(run) > min(d.a.End()-d.a.Len(), arena.MaxListBytes) {
				return fault{codeTooLarge, d.here()}
			}
			d.pos += uint32(run) + 2
			return d.strung(text{b: body[:run]}, d.here()-uint32(run)-2, n, s)
		}
	}
	d.str = quoted{open: true, keep: keep, at: d.here(), p: d.a.Len(), t: n.ty, s: s}
	d.pos++
	return d.unquote()
}

// unquote reads on in the open string, as far as the window has it, checks UTF-8 and undoes escapes. bad_utf8
// is held until the closing quote, so a syntax error anywhere in the string is reported first. A string that is
// too long, or that the arena has no room for, is too_large where it passes that.
func (d *Decoder) unquote() fault {
	q := &d.str
	if end := d.a.Len(); q.keep && end != q.p+q.n {
		// Values were added since the last piece, and the string goes on after them.
		if to := d.room(end); int(q.n) > len(to) {
			return fault{codeTooLarge, q.at}
		}
		copy(d.buf[end:], d.buf[q.p:q.p+q.n])
		q.p = end
	}
	to := d.room(q.p)
	for {
		in := d.in[d.pos:]
		run, ascii := plainRun(in)
		more := run == len(in)
		if more && !ascii {
			run -= cutRune(in)
		}
		q.bad = q.bad || !ascii && !utf8.Valid(in[:run])
		if q.keep {
			if run > len(to)-int(q.n) {
				return fault{codeTooLarge, q.at}
			}
			q.n += uint32(copy(to[q.n:], in[:run]))
		}
		d.pos += uint32(run)
		switch {
		case more && d.ended:
			return fault{codeSyntax, d.base + uint32(len(d.in))}
		case more:
		case in[run] == '"':
			if q.bad {
				return fault{codeBadUTF8, q.at}
			}
			d.pos++
			if q.keep {
				d.a.SetLen(q.p + q.n)
			}
			q.open = false
			return d.strung(text{d.buf[q.p : q.p+q.n], q.p}, q.at, d.node(q.t), q.s)
		case in[run] != '\\':
			return d.syntax()
		default:
			r, size, cut := escape(in[run:])
			if more = cut && !d.ended; more {
				break
			}
			if r == badEscape {
				return fault{codeSyntax, d.here() + min(size, 2)}
			}
			d.pos += size
			if q.bad = q.bad || r == loneSurrogate; !q.bad && q.keep {
				if utf8.RuneLen(r) > len(to)-int(q.n) {
					return fault{codeTooLarge, q.at}
				}
				q.n += uint32(utf8.EncodeRune(to[q.n:], r))
			}
		}
		if more {
			if q.keep {
				d.a.SetLen(q.p + q.n)
			}
			return fault{}
		}
	}
}

// room returns the bytes from p, the end of the values, that a string may take.
func (d *Decoder) room(p uint32) []byte {
	return d.buf[p:min(uint64(d.a.End()), uint64(p)+arena.MaxListBytes)]
}

// skipping is the JSON that is read without a value to decode it to, inside a value at level open: a value of
// the wrong type, or the members of a tagged variant's object that its tag doesn't start. Every byte is checked
// as decoding does. Each array or object is a level, so one past level 64 fails depth_limit. objects has a bit
// for each of the depth that are open, 1 for an object. The depth stays at most maxDepth, so 64 bits hold them.
type skipping struct {
	on      bool
	depth   uint32
	open    uint32
	objects uint64
	then    fault // what the decode fails with after it, if it does
}

// skipped ends a value of the skipped JSON, and all of it with its last.
func (d *Decoder) skipped() fault {
	d.phase = phNext
	if d.skip.depth > 0 {
		return fault{}
	}
	d.skip.on = false
	return d.skip.then
}

// mismatch fails with wrong_type at the value at pos once it is skipped inside a value at level open,
// so a syntax error inside it is reported first. It returns syntax if no value starts there.
func (d *Decoder) mismatch(open uint32) fault {
	if !isValue(d.peek()) {
		return d.syntax()
	}
	d.skip = skipping{on: true, open: open, then: fault{codeWrongType, d.here()}}
	d.phase = phValue
	return fault{}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
