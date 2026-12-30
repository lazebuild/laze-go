// Package escape holds the escapers a template hole writes through (laze spec/template.md
// Escapers, program.json#escaper), shared by the machine's emit and the trusted constructors.
// Each works on bytes, and folds and classes ASCII only. Append and the other Append functions
// append to dst and return it. Len and the other Len functions return how many bytes the matching
// Append function would append, and write nothing. Quote writes a name as an error shows it.
package escape

import (
	"strconv"
	"unicode/utf8"
)

// These are the escapers, as program.json#escaper numbers them.
const (
	Text = iota
	Verbatim
	URL
	Normalise
	Component
	ResourceComponent
	JSON
)

// InvalidURL is what the URL filter writes for a value it replaces.
const InvalidURL = "about:invalid#laze"

// InvalidComponent is what the resource component filter writes for a value it replaces.
const InvalidComponent = "laze-invalid"

// Replacement returns what the filter of esc writes instead of s, or "" if it lets s pass or esc has none.
func Replacement(esc int, s []byte) string {
	switch {
	case esc == URL && !SafeScheme(s):
		return InvalidURL
	case esc == ResourceComponent && !resourceComponent(s):
		return InvalidComponent
	}
	return ""
}

// Append appends the start of s, which the filter of esc lets pass, to dst through esc, as much as surely fits in
// its capacity. It returns the rest of s.
func Append(dst []byte, esc int, s []byte) ([]byte, []byte) {
	n, room := len(s), cap(dst)-len(dst)
	if esc == Verbatim || esc == ResourceComponent {
		n = min(n, room)
		return append(dst, s[:n]...), s[n:]
	}
	// An escape is 6 bytes at most for each byte.
	if n > room/6 {
		n = room / 6
	}
	switch esc {
	case Text:
		return AppendText(dst, s[:n]), s[n:]
	case URL, Normalise, Component:
		return percent(dst, s, n, esc != Component), s[n:]
	case JSON:
		return appendJSON(dst, s, n)
	}
	panic("escape: no escaper " + strconv.Itoa(esc))
}

// resourceComponent reports whether s is [A-Za-z0-9._~-]* without a leading dot.
func resourceComponent(s []byte) bool {
	if len(s) > 0 && s[0] == '.' {
		return false
	}
	for _, c := range s {
		if !alnum(c) && c != '.' && c != '_' && c != '~' && c != '-' {
			return false
		}
	}
	return true
}

func alnum(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' }

func hexDigit(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// SafeScheme reports whether the URL s has no scheme, or http, https, mailto or tel in any ASCII
// case. It reports whether its text up to the first of :/?# does not end in : after another
// scheme.
func SafeScheme[S string | []byte](s S) bool {
	for i := range len(s) {
		switch s[i] {
		case '/', '?', '#':
			return true
		case ':':
			p := s[:i]
			return foldEqual(p, "http") || foldEqual(p, "https") || foldEqual(p, "mailto") || foldEqual(p, "tel")
		}
	}
	return true
}

// foldEqual reports whether s is t, a lower-case ASCII word, ignoring ASCII case.
func foldEqual[S string | []byte](s S, t string) bool {
	if len(s) != len(t) {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != t[i] {
			return false
		}
	}
	return true
}

// keep reports whether percent keeps byte s[i] as it is, and with norm, whether it writes & as
// &amp;. It does as html/template's urlEscaper and urlNormalizer do, whose output its attribute
// escaper then takes.
func keep(s []byte, i int, norm bool) bool {
	switch c := s[i]; c {
	case '!', '#', '$', '*', '+', ',', '/', ':', ';', '=', '?', '@', '[', ']':
		return norm
	case '-', '.', '_', '~':
		return true
	case '%':
		return norm && i+2 < len(s) && hexDigit(s[i+1]) && hexDigit(s[i+2])
	default:
		return alnum(c)
	}
}

const hex = "0123456789abcdef"

// percent appends the first n bytes of s with each byte but the unreserved ones as %XX, or with norm keeping the
// reserved ones and valid %XX too and writing & as &amp;.
func percent(dst, s []byte, n int, norm bool) []byte {
	last := 0
	for i, c := range s[:n] {
		if c == '&' && norm {
			dst = append(append(dst, s[last:i]...), "&amp;"...)
			last = i + 1
			continue
		}
		if keep(s, i, norm) {
			continue
		}
		dst = append(append(dst, s[last:i]...), '%', hex[c>>4], hex[c&15])
		last = i + 1
	}
	return append(dst, s[last:n]...)
}

// textReplacement returns what element content writes for c, or "" for c itself. It writes & < > "
// ' as character references, and NUL and ESC as U+FFFD.
func textReplacement(c byte) string {
	switch c {
	case '&':
		return "&amp;"
	case '<':
		return "&lt;"
	case '>':
		return "&gt;"
	case '"':
		return "&#34;"
	case '\'':
		return "&#39;"
	case 0, 0x1b:
		return "\uFFFD"
	}
	return ""
}

// AppendText appends s as element content writes it, as Append with Text does.
func AppendText[S string | []byte](dst []byte, s S) []byte {
	last := 0
	for i := range len(s) {
		if r := textReplacement(s[i]); r != "" {
			dst = append(append(dst, s[last:i]...), r...)
			last = i + 1
		}
	}
	return append(dst, s[last:]...)
}

// TextLen returns the length of what AppendText writes for s.
func TextLen[S string | []byte](s S) uint64 {
	n := uint64(len(s))
	for i := range len(s) {
		n += uint64(max(len(textReplacement(s[i])), 1) - 1)
	}
	return n
}

// scriptEscape returns the escape of the character at the start of j that a script can't hold as
// it is, and its length, or 0. It escapes < > & as \u003c \u003e \u0026, and U+2028 and U+2029 as
// \u2028 and \u2029, so JSON text can't end a script, open a comment, or end a line in older
// JavaScript.
func scriptEscape(j []byte) (string, int) {
	switch j[0] {
	case '<':
		return `\u003c`, 1
	case '>':
		return `\u003e`, 1
	case '&':
		return `\u0026`, 1
	case 0xe2:
		if len(j) >= 3 && j[1] == 0x80 && j[2] == 0xa8 {
			return `\u2028`, 3
		}
		if len(j) >= 3 && j[1] == 0x80 && j[2] == 0xa9 {
			return `\u2029`, 3
		}
	}
	return "", 0
}

// jsonEscape returns the escape of the character at the start of s in a JSON string, through
// the script escapes, and its length, or 0 for a byte written as it is. A control without a short
// escape is "" and 1, which jsonControl writes.
func jsonEscape(s []byte) (string, int) {
	switch c := s[0]; c {
	case '"':
		return `\"`, 1
	case '\\':
		return `\\`, 1
	case '\n':
		return `\n`, 1
	case '\r':
		return `\r`, 1
	case '\t':
		return `\t`, 1
	case 0x08:
		return `\b`, 1
	case 0x0c:
		return `\f`, 1
	default:
		if c < 0x20 {
			return "", 1
		}
	}
	return scriptEscape(s)
}

// appendJSON appends the first n bytes of s, and what is left of the last character that a script can't hold, as a
// JSON string without its quotes (laze spec/json.md), through the script escapes. It returns the rest.
func appendJSON(dst, s []byte, n int) ([]byte, []byte) {
	last, i := 0, 0
	for i < n {
		r, k := jsonEscape(s[i:])
		if k == 0 {
			i++
			continue
		}
		dst = append(dst, s[last:i]...)
		if r == "" {
			dst = append(dst, '\\', 'u', '0', '0', hex[s[i]>>4], hex[s[i]&15])
		} else {
			dst = append(dst, r...)
		}
		i += k
		last = i
	}
	return append(dst, s[last:i]...), s[i:]
}

// Quote returns s, the name of a case, as an error shows it (laze spec/program.md Errors). The
// name is in double quotes, with " and \ after a backslash, tab, line feed, carriage return and
// NUL as \t, \n, \r and \0, and each other byte below 0x20 and 0x7F as \u{h}.
func Quote(s []byte) string {
	out := []byte{'"'}
	for _, r := range string(s) {
		switch r {
		case '"', '\\':
			out = append(out, '\\', byte(r))
		case '\n':
			out = append(out, `\n`...)
		case '\r':
			out = append(out, `\r`...)
		case '\t':
			out = append(out, `\t`...)
		case 0:
			out = append(out, `\0`...)
		default:
			if r < 0x20 || r == 0x7f {
				out = append(out, `\u{`...)
				out = strconv.AppendUint(out, uint64(r), 16)
				out = append(out, '}')
			} else {
				out = utf8.AppendRune(out, r)
			}
		}
	}
	return string(append(out, '"'))
}
