package lazejson

var (
	Escape       = escape
	IsSpace      = isSpace
	PlainRun     = plainRun
	StartsNumber = startsNumber
)

// CloseQuote returns the offset of the `"` closing the string whose body starts at i, or len(in).
func CloseQuote(in []byte, i uint32) uint32 {
	if q, ok := closeQuote(in, i); ok {
		return q
	}
	return uint32(len(in))
}

// PointerAt is the pointer of the value at offset in text.
func PointerAt(text []byte, offset uint32) string { return pointer(text[:min(int(offset), len(text))]) }
