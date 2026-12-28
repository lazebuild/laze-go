package lazecbor_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/iotest"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazecbor"
	"laze.build/laze/lazejson"
)

type suiteError struct {
	Code, Pointer string
	Offset        int64
}

// encoding is a case's encoding of its value: its bytes, or the error that encoding it gives. A case
// that has none for a format leaves it nil.
type encoding struct {
	text string
	err  *suiteError
}

func (e *encoding) UnmarshalJSON(b []byte) error {
	if b[0] == '"' {
		return json.Unmarshal(b, &e.text)
	}
	return json.Unmarshal(b, &e.err)
}

type suiteCase struct {
	Type, CBOR, Arena string
	Root              uint32
	JSON, Map, Array  *encoding
	Error             *suiteError

	name string
	ty   laze.Type
}

// loadSuite reads every case file of conformance/cbor, with their schemas' models.
func loadSuite(t testing.TB) []*suiteCase {
	var cases []*suiteCase
	for _, f := range lazetest.ReadCases[*suiteCase](t, "cbor") {
		for i, c := range f.Cases {
			c.name, c.ty = fmt.Sprintf("%s %d %s", f.Name, i, c.Type), lazetest.Lookup(t, f.Model, c.Type)
			cases = append(cases, c)
		}
	}
	return cases
}

// decode decodes in as ty into an arena that holds a value, by Unmarshal. It checks that a decoded
// value is valid, that a failed decode leaves the arena as it was, and that UnmarshalRead does the same a
// byte at a time.
func decode(ty laze.Type, in []byte) (laze.Value, error) {
	c := newCodec(ty)
	before := bytes.Repeat([]byte{0xa5}, laze.Reserved+4)
	a, b := laze.MakeArena(slices.Clone(before), laze.MaxSize), laze.MakeArena(slices.Clone(before), laze.MaxSize)
	v, err := c.Unmarshal(in, &a)
	read, rerr := c.UnmarshalRead(iotest.OneByteReader(bytes.NewReader(in)), &b)
	code, off := codeAt(err)
	if rcode, roff := codeAt(rerr); rcode != code || roff != off || read.View.Offset != v.View.Offset || !bytes.Equal(b.Bytes(), a.Bytes()) {
		return v, fmt.Errorf("read a byte at a time: %v, not %v", rerr, err)
	}
	if err != nil {
		if !bytes.Equal(a.Bytes(), before) {
			return v, fmt.Errorf("arena changed by failed decode: %w", err)
		}
		return v, err
	}
	if _, err := laze.Validate(new(laze.Arena), v); err != nil {
		return v, fmt.Errorf("invalid value: %w", err)
	}
	return v, nil
}

// errGone is the error of a writer that refuses its writes.
var errGone = errors.New("the reader is gone")

// refusing is a writer that counts its writes, and refuses each.
type refusing int

func (w *refusing) Write([]byte) (int, error) {
	*w++
	return 0, errGone
}

// checkEncoding checks that v encodes as want by MarshalAppend, into an output already holding bytes,
// that a failed encode leaves it as it was, that MarshalWrite encodes alike, and that a writer's error
// ends the writes.
func checkEncoding(v laze.Value, form lazecbor.Form, want *encoding) error {
	c := newCodec(v.Type)
	out, err := c.MarshalAppend([]byte("prefix"), v, form)
	var w bytes.Buffer
	if werr := c.MarshalWrite(&w, v, form); fmt.Sprint(werr) != fmt.Sprint(err) || err == nil && "prefix"+w.String() != string(out) {
		return fmt.Errorf("MarshalWrite: %v %x, MarshalAppend: %v %x", werr, &w, err, out)
	}
	var refuse refusing
	if werr := c.MarshalWrite(&refuse, v, form); err == nil && (werr != errGone || refuse != 1) {
		return fmt.Errorf("a refusing writer: %v after %d writes", werr, refuse)
	}
	if want.err != nil {
		if e, ok := err.(*lazecbor.Error); !ok || e.Code != want.err.Code || e.Pointer != want.err.Pointer || string(out) != "prefix" {
			return fmt.Errorf("encodes as %x, %v, want %v", out, err, *want.err)
		}
		return nil
	}
	if got := hex.EncodeToString(bytes.TrimPrefix(out, []byte("prefix"))); err != nil || got != want.text {
		return fmt.Errorf("encodes as %s, %v, want %s", got, err, want.text)
	}
	return nil
}

// reordered are the types whose array form puts the parts of a value in the arena in another order than
// their JSON and map form do. Those have the members of a rest field after the other fields, a key before
// the box of its entry, and a tag before the box of its payload.
var reordered = map[string]bool{"restEs": true, "boxEs": true, "boxRest": true, "tvBox": true}

func sameValue(a, b laze.Value) bool {
	return a.View.Offset == b.View.Offset && bytes.Equal(a.View.Arena.Bytes(), b.View.Arena.Bytes())
}

// run returns the failure, if any, of one case.
func (c *suiteCase) run(t *testing.T) error {
	if c.CBOR != "" || c.Error != nil {
		v, err := decode(c.ty, lazetest.Unhex(t, c.CBOR))
		if c.Error != nil {
			want := &lazecbor.Error{Code: c.Error.Code, Offset: c.Error.Offset, Pointer: c.Error.Pointer}
			if e, ok := err.(*lazecbor.Error); !ok || *e != *want {
				return fmt.Errorf("got %v, want %v", err, want)
			}
			return nil
		}
		if err != nil {
			return err
		}
		return checkEncoding(v, lazecbor.Array, c.Array)
	}
	var values []laze.Value
	if c.Arena != "" {
		mem := lazetest.Unhex(t, c.Arena)
		a := laze.MakeArena(mem, uint32(len(mem)))
		values = append(values, laze.Value{Type: c.ty, View: laze.View{Arena: &a, Offset: c.Root}})
	}
	if c.JSON != nil && c.JSON.err == nil && c.Arena == "" {
		a := laze.MakeArena(bytes.Repeat([]byte{0xa5}, laze.Reserved+4), laze.MaxSize)
		v, err := new(lazejson.Codec).Unmarshal(c.ty, []byte(c.JSON.text), &a)
		if err != nil {
			return err
		}
		values = append(values, v)
	}
	for _, f := range forms {
		want := c.Map
		if f.form == lazecbor.Array {
			want = c.Array
		}
		if want.err != nil {
			continue
		}
		in := lazetest.Unhex(t, want.text)
		v, err := decode(c.ty, in)
		if err != nil {
			return fmt.Errorf("%s form: %v", f.name, err)
		}
		values = append(values, v)
		if c.Arena == "" && !sameValue(values[0], v) && !(f.form == lazecbor.Array && reordered[c.Type]) {
			return fmt.Errorf("%s form: another arena %x, not %x", f.name, v.View.Arena.Bytes(), values[0].View.Arena.Bytes())
		}
		for i := range in {
			if _, err := decode(c.ty, in[:i]); err == nil || err.(*lazecbor.Error).Code != "syntax" {
				return fmt.Errorf("%s form: prefix of %d bytes: %v", f.name, i, err)
			}
		}
		_, err = decode(c.ty, append(in, 0))
		if e, ok := err.(*lazecbor.Error); !ok || *e != (lazecbor.Error{Code: "syntax", Offset: int64(len(in))}) {
			return fmt.Errorf("%s form: a byte after it: %v", f.name, err)
		}
	}
	for _, v := range values {
		if err := checkEncoding(v, lazecbor.Map, c.Map); err != nil {
			return fmt.Errorf("map form: %w", err)
		}
		if err := checkEncoding(v, lazecbor.Array, c.Array); err != nil {
			return fmt.Errorf("array form: %w", err)
		}
		if c.JSON == nil {
			continue
		}
		text, err := new(lazejson.Codec).MarshalAppend(nil, new(laze.Arena), v)
		if e, ok := err.(*lazejson.Error); ok != (c.JSON.err != nil) || ok && (e.Code != c.JSON.err.Code || e.Pointer != c.JSON.err.Pointer) || string(text) != c.JSON.text {
			return fmt.Errorf("JSON: %s, %v, want %+v", text, err, c.JSON)
		}
	}
	return nil
}

func TestCBORSuite(t *testing.T) {
	cases := loadSuite(t)
	var fails []string
	for _, c := range cases {
		if err := c.run(t); err != nil {
			fails = append(fails, fmt.Sprintf("%s: %.200s: %v", c.name, c.CBOR, err))
		}
	}
	lazetest.Report(t, "CBOR", len(cases), fails)
	t.Logf("%d cases", len(cases))
}
