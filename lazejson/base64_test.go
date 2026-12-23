package lazejson

import (
	"bytes"
	"testing"

	meta "laze.build/laze/internal/schema"
)

// FuzzBase64 checks decoding in place against encoding/base64 decoding into a slice of its own,
// without its newline skipping. Its seeds hold every length up to 64 bytes in each alphabet.
func FuzzBase64(f *testing.F) {
	for _, s := range []string{"", "AA", "AA==", "QR==", "+/8", "-_8=", "QQ\n"} {
		f.Add([]byte(s), uint8(0))
	}
	data := make([]byte, 64)
	for i := range data {
		data[i] = byte(i * 151)
	}
	for n := range len(data) + 1 {
		for b, enc := range base64Encodings {
			f.Add(enc.AppendEncode(nil, data[:n]), uint8(b))
		}
	}
	f.Fuzz(func(t *testing.T, text []byte, alphabet uint8) {
		b := meta.Base64(alphabet % 4)
		want, err := base64Encodings[b].DecodeString(string(text))
		ok := err == nil && !bytes.ContainsAny(text, "\r\n")
		buf := bytes.Clone(text)
		n, got := decodeBase64(buf, b)
		if got != ok {
			t.Fatalf("%q %v: decoded %v, encoding/base64 %v", text, b, got, ok)
		}
		if ok && !bytes.Equal(buf[:n], want) {
			t.Fatalf("%q %v: %x, want %x", text, b, buf[:n], want)
		}
	})
}
