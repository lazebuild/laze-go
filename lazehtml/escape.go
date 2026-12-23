// Package lazehtml holds the trusted types of HTML: Html, Url and ResourceUrl.
//
// A template that writes HTML escapes a string for its place in the page, and writes a value of a
// trusted type there as it is. EscapeHtml and SanitizeUrl make a trusted value of any string. A Trust
// func makes one of text that the caller vouches for.
//
// A Report names a value that a template replaced, such as a URL with the scheme javascript.
package lazehtml

import (
	"math"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/escape"
)

// EscapeHtml allocates s in a, written as text: &, <, >, " and ' as character references, and NUL
// and ESC as U+FFFD. The result is safe for any string. If a has no room, it fails with
// laze.ErrTooLarge.
func EscapeHtml(a *laze.Arena, s string) (HtmlRef, error) {
	n := escape.TextLen(s)
	if n > math.MaxUint32 {
		return HtmlRef{}, laze.ErrTooLarge
	}
	l, err := a.NewList(uint32(n), 1, 1)
	if err != nil {
		return HtmlRef{}, err
	}
	escape.AppendText(l.Bytes()[:0], s)
	return HtmlRef{laze.String(l)}, nil
}

// SanitizeUrl allocates s in a if it has no scheme or its scheme is http, https, mailto or tel, in
// any case, and about:invalid#laze if not. The result is safe for any string. A template in HTML
// mode applies the same check to a string at the start of a URL attribute.
func SanitizeUrl(a *laze.Arena, s string) (UrlRef, error) {
	if !escape.SafeScheme(s) {
		s = escape.InvalidURL
	}
	t, err := a.NewString(s)
	return UrlRef{t}, err
}

// Message returns what the filter replaced and what it wrote in its place.
func (x Filter) Message() string {
	if x == FilterUrl {
		return "a URL with a scheme other than http, https, mailto or tel, written as " + escape.InvalidURL
	}
	return "a resource URL component other than [A-Za-z0-9._~-]* without a leading dot, written as " + escape.InvalidComponent
}

// String returns the report as "label:line:col: message".
func (x Report) String() string {
	return x.Label().String() + ":" + strconv.FormatUint(uint64(x.Line()), 10) + ":" + strconv.FormatUint(uint64(x.Col()), 10) + ": " + x.Filter().Message()
}
