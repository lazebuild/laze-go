package lazecbor_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazecbor"
	"laze.build/laze/lazejson"
)

// window is the size of a new window of UnmarshalRead.
const window = 1 << 14

// messageOf returns the message of the value that the JSON text is of the type c has.
func messageOf(t *testing.T, c codec, text string, form lazecbor.Form) []byte {
	t.Helper()
	v, err := new(lazejson.Codec).Unmarshal(c.t, []byte(text), new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := c.MarshalAppend(nil, v, form)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

// TestManyImports checks a record with fields of more packages than a path through imports holds. The
// codec keeps the schemas of one field at a time.
func TestManyImports(t *testing.T) {
	m := lazetest.ManyImports(t)
	for _, x := range []struct{ ty, text string }{
		{"r", `{}`}, {"r", `{"f79":1}`}, {"v", `"a"`}, {"v", `{"t":"a","f0":1,"f79":2}`},
	} {
		c := newCodec(lazetest.Lookup(t, m, x.ty))
		for _, f := range forms {
			v, err := c.Unmarshal(messageOf(t, c, x.text, f.form), new(laze.Arena))
			if err != nil {
				t.Fatalf("%s, %s form: %v", x.text, f.name, err)
			}
			if out, err := new(lazejson.Codec).MarshalAppend(nil, new(laze.Arena), v); err != nil || string(out) != x.text {
				t.Errorf("%s, %s form: decoded as %s, %v", x.text, f.name, out, err)
			}
		}
	}
}

// TestDeepImports checks an untagged variant with two cases that are a list of u8, each through imports of
// more packages than half of what a path through them holds. The codec looks at both cases for one value.
func TestDeepImports(t *testing.T) {
	const packages = 60
	m, err := lazetest.Build(`{"$schema":"laze:schema","$package":"example:root","$use":{"s":"example:s1","l":"example:l1"},
		"v":{"$type":"variant","$json":{"untagged":true},"s":"s.t","l":"l.t"}}`, func(name string) ([]byte, error) {
		var side byte
		var i int
		if _, err := fmt.Sscanf(name, "example:%c%d", &side, &i); err != nil {
			return nil, err
		}
		of := fmt.Sprintf(`"$use":{"p":"example:%c%d"},"t":{"$type":"box","of":"p.t"}`, side, i+1)
		if i == packages {
			of = map[byte]string{
				's': `"t":{"$type":"list","of":"u8","$json":{"base64":"std"}}`,
				'l': `"t":{"$type":"list","of":"u8"}`,
			}[side]
		}
		return []byte(`{"$schema":"laze:schema","$package":"` + name + `",` + of + `}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := newCodec(lazetest.Lookup(t, m, "v"))
	for _, want := range []string{"\x42\x01\x02", "\x82\x01\x02"} {
		v, err := c.Unmarshal([]byte(want), new(laze.Arena))
		if err != nil {
			t.Fatalf("%x: %v", want, err)
		}
		if out, err := c.MarshalAppend(nil, v, lazecbor.Map); err != nil || string(out) != want {
			t.Errorf("%x: encoded as %x, %v", want, out, err)
		}
	}
}

// TestLongKey checks that a key that the arena has no room for fails at the key, in a map and in a "..."
// field.
func TestLongKey(t *testing.T) {
	m := lazetest.Model(t, `{"$schema":"laze:schema","$package":"example:case",
		"m":{"$type":"map","key":"string","value":"u8"},
		"r":{"$type":"record","all":{"$type":"m","$json":{"name":"..."}}}}`)
	for _, ty := range []string{"m", "r"} {
		c, small := newCodec(lazetest.Lookup(t, m, ty)), laze.MakeArena(nil, 64)
		_, err := c.Unmarshal([]byte("\xa1\x78\x40"+strings.Repeat("k", 64)+"\x01"), &small)
		if e, ok := err.(*lazecbor.Error); !ok || *e != (lazecbor.Error{Code: "too_large", Offset: 1}) {
			t.Errorf("%s: %v", ty, err)
		}
	}
}

// TestRepeatRoom checks that a record with a "..." field and an arena too small to find its first repeated
// key fails with too_large, and never with a later repeat.
func TestRepeatRoom(t *testing.T) {
	m := lazetest.Model(t, `{"$schema":"laze:schema","$package":"example:case",
		"es":{"$type":"list","of":{"$type":"record","key":"string","value":"u8"},"$json":{"entries":true}},
		"r":{"$type":"record","a":"u8","all":{"$type":"es","$json":{"name":"..."}}}}`)
	c := newCodec(lazetest.Lookup(t, m, "r"))
	for size := laze.Reserved; size < 200; size++ {
		a := laze.MakeArena(nil, uint32(size))
		code, at := codeAt(second(c.Unmarshal([]byte("\xa5\x61a\x01\x61d\x01\x61c\x01\x61d\x01\x61a\x01"), &a)))
		if code == "duplicate_key" && at == 12 {
			return // the second d, whose key is found once all the keys are sorted
		}
		if code != "too_large" {
			t.Fatalf("an arena of %d bytes: %q at %d", size, code, at)
		}
	}
	t.Error("no arena has room for the repeat")
}

// TestFits checks that a value read a byte at a time, or in chunks, fits in the arenas that it fits in
// from memory.
func TestFits(t *testing.T) {
	m := lazetest.Model(t, `{"$schema":"laze:schema","$package":"example:case",
		"r":{"$type":"record","aLongName":"string","tags":{"$type":"map","key":"string","value":"u8"}}}`)
	c := newCodec(lazetest.Lookup(t, m, "r"))
	whole := messageOf(t, c, `{"aLongName":"abcdefgh","tags":{"a longer key":1,"b":2}}`, lazecbor.Map)
	chunks := bytes.Replace(whole, []byte("\x68abcdefgh"), []byte("\x7f\x63abc\x65defgh\xff"), 1)
	fits := 0
	for size := laze.Reserved; size < 200; size++ {
		want, at := codeAt(second(c.Unmarshal(whole, new(laze.MakeArena(nil, uint32(size))))))
		got, gotAt := codeAt(second(c.UnmarshalRead(iotest.OneByteReader(bytes.NewReader(whole)), new(laze.MakeArena(nil, uint32(size))))))
		if got != want || gotAt != at {
			t.Errorf("an arena of %d bytes: %q at %d, want %q at %d", size, got, gotAt, want, at)
		}
		if got, _ := codeAt(second(c.Unmarshal(chunks, new(laze.MakeArena(nil, uint32(size)))))); got != want {
			t.Errorf("an arena of %d bytes, in chunks: %q, want %q", size, got, want)
		}
		if want == "" {
			fits++
		}
	}
	if fits == 0 || fits == 200-laze.Reserved {
		t.Errorf("%d of the decodes fit", fits)
	}
}

// TestReadWindow checks that the window holds a tagged variant's map only while the tag is looked for,
// and that a reader's error is returned as it is, with the arena as it was.
func TestReadWindow(t *testing.T) {
	m := lazetest.Model(t, `{"$schema":"laze:schema","$package":"example:case",
		"shape":{"$type":"variant","$json":{"tag":"kind"},"named":"named"},
		"named":{"$type":"record","tags":{"$type":"map","key":"string","value":"u32"}}}`)
	c := newCodec(lazetest.Lookup(t, m, "shape"))
	fixed := laze.MakeArena(nil, laze.Reserved+window)
	c.work = &fixed
	var tags []string
	for i := range 3000 {
		tags = append(tags, fmt.Sprintf(`"k%d":%d`, i, i))
	}
	first := messageOf(t, c, `{"kind":"named","tags":{`+strings.Join(tags, ",")+`}}`, lazecbor.Map)
	tag := []byte("\x64kind\x65named")
	last := append(bytes.Replace(first, tag, nil, 1), tag...)

	a := new(laze.Arena)
	if _, err := c.UnmarshalRead(bytes.NewReader(first), a); err != nil {
		t.Errorf("the tag first: %v", err)
	}
	if code, _ := codeAt(second(c.UnmarshalRead(bytes.NewReader(last), new(laze.Arena)))); code != "too_large" {
		t.Errorf("the tag last: %q, want too_large for the map that the window keeps", code)
	}
	if _, err := c.Unmarshal(last, new(laze.Arena)); err != nil {
		t.Errorf("the tag last, from memory: %v", err)
	}

	a.Reset()
	r := io.MultiReader(bytes.NewReader(first[:window+100]), iotest.ErrReader(errGone))
	if _, err := c.UnmarshalRead(r, a); !errors.Is(err, errGone) || a.Len() != 0 {
		t.Errorf("a reader's error: %v, with %d bytes in the arena", err, a.Len())
	}
}

// TestWritePieces checks that a writer is given a long string and long bytes as they are, and the rest in
// pieces.
func TestWritePieces(t *testing.T) {
	m := lazetest.Model(t, `{"$schema":"laze:schema","$package":"example:case",
		"r":{"$type":"record","text":"string","numbers":{"$type":"list","of":"u32"},"bytes":{"$type":"list","of":"u8"}}}`)
	c := newCodec(lazetest.Lookup(t, m, "r"))
	const long = 100_000
	zeros := strings.Repeat("0,", long-1) + "0"
	v, err := new(lazejson.Codec).Unmarshal(c.t, []byte(`{"text":"`+strings.Repeat("a", long)+`","numbers":[`+zeros+`],"bytes":[`+zeros+`]}`), new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	var w pieces
	if err := c.MarshalWrite(&w, v, lazecbor.Array); err != nil {
		t.Fatal(err)
	}
	if want, _ := c.MarshalAppend(nil, v, lazecbor.Array); !bytes.Equal(w.out.Bytes(), want) {
		t.Error("another message than MarshalAppend's")
	}
	if w.long != 2 || w.most > 10<<10 {
		t.Errorf("%d pieces of a whole string, and others of up to %d bytes", w.long, w.most)
	}
}

// TestWritePanic checks that a Codec whose writer panicked marshals the next value whole.
func TestWritePanic(t *testing.T) {
	m := lazetest.Model(t, `{"$schema":"laze:schema","$package":"example:case","l":{"$type":"list","of":"string"}}`)
	c := newCodec(lazetest.Lookup(t, m, "l"))
	msg := messageOf(t, c, `["`+strings.Repeat("a", 3000)+`","`+strings.Repeat("b", 3000)+`"]`, lazecbor.Array)
	v, err := c.Unmarshal(msg, new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { recover() }()
		c.MarshalWrite((*bytes.Buffer)(nil), v, lazecbor.Array)
	}()
	if out, err := c.MarshalAppend(nil, v, lazecbor.Array); err != nil || !bytes.Equal(out, msg) {
		t.Errorf("%d bytes, want %d, %v", len(out), len(msg), err)
	}
}

// pieces is a writer that counts the writes of 100,000 bytes, and has the most bytes of any other.
type pieces struct {
	out        bytes.Buffer
	long, most int
}

func (w *pieces) Write(b []byte) (int, error) {
	if len(b) == 100_000 {
		w.long++
	} else {
		w.most = max(w.most, len(b))
	}
	return w.out.Write(b)
}
