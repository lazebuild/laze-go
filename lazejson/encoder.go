package lazejson

import laze "laze.build/laze"

// Encoder writes values as compact JSON for an HTML page's script. It writes as Codec.MarshalAppend
// does, with each <, > and & as \u003c, \u003e and \u0026 and each U+2028 and U+2029 as \u2028
// and \u2029. Those appear only in strings, where the escape means the same, so the text can't end
// a script, open a comment, or end a line in older JavaScript. Its zero value is ready, and is all the
// memory it uses. It is for one goroutine at a time.
//
// Len counts through 512 bytes of free. An entries list whose keys are not in ascending order sorts in the
// rest, 4 bytes for each entry. If free can't hold them, Len and Append fail with too_large.
type Encoder struct{ e encoder }

// Len returns the length of the text Append would append for the valid value at v of type t, or
// the code of why it can't be written, as Error has it, else "". It stores none of the text.
func (e *Encoder) Len(free []byte, t laze.Type, v laze.View) (uint64, string) {
	if len(free) < countSize {
		return 0, codeTooLarge.String()
	}
	x := &e.e
	x.html, x.count, x.n = true, true, 0
	out, code := x.encode(t, v, free[:0:countSize], free[countSize:])
	x.count = false
	return x.n + uint64(len(out)), code.String()
}

// Append appends the text of the valid value at v of type t to dst, as Len measures it. On
// failure dst is returned as it was, with its spare capacity written.
func (e *Encoder) Append(dst, free []byte, t laze.Type, v laze.View) ([]byte, string) {
	x := &e.e
	x.html = true
	start := len(dst)
	out, code := x.encode(t, v, dst, free)
	if code != 0 {
		return out[:start], code.String()
	}
	return out, ""
}
