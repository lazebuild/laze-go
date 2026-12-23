package lazejson

import (
	"bytes"
	"encoding/base64"

	meta "laze.build/laze/internal/schema"
)

// The codec uses base64 (RFC 4648) for a list<u8> with $json base64, with one alphabet per type,
// padded or not. Only the text encoding writes decodes, so the two are inverses.
var base64Encodings = [...]*base64.Encoding{
	meta.Base64Std:    base64.StdEncoding.Strict(),
	meta.Base64RawStd: base64.RawStdEncoding.Strict(),
	meta.Base64Url:    base64.URLEncoding.Strict(),
	meta.Base64RawUrl: base64.RawURLEncoding.Strict(),
}

// decodeBase64 decodes the text buf in base64 b in place, to its front, and returns the decoded
// length. It reports false if buf is not what encoding writes: a byte outside the alphabet, a line
// break, padding a padded alphabet lacks or a raw one has, or nonzero bits after the last byte.
// It relies on encoding/base64 reading each group of text before it writes the group's bytes,
// which FuzzBase64 checks.
func decodeBase64(buf []byte, b meta.Base64) (uint32, bool) {
	if bytes.ContainsAny(buf, "\r\n") {
		return 0, false
	}
	n, err := base64Encodings[b].Decode(buf, buf)
	return uint32(n), err == nil
}
