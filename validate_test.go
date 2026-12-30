package laze_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	meta "laze.build/laze/internal/schema"
)

// words returns the words' little-endian bytes.
func words(ws ...uint32) []byte {
	b := make([]byte, 4*len(ws))
	for i, w := range ws {
		binary.LittleEndian.PutUint32(b[4*i:], w)
	}
	return b
}

func validateCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return "ok"
	}
	e, ok := err.(*laze.ValidateError)
	if !ok {
		t.Fatalf("error %T", err)
	}
	return fmt.Sprintf("%s %d", e.Code, e.Offset)
}

// validateCase validates mem at off as ty.
type validateCase struct {
	ty   string
	mem  []byte
	off  uint32
	want string
}

func checkValidate(t *testing.T, m *laze.Linked, cases []validateCase) {
	t.Helper()
	for i, c := range cases {
		err := laze.Validate(lazetest.Arena(), laze.Value{Type: lookup(t, m, c.ty), View: view(c.mem, c.off)})
		if got := validateCode(t, err); got != c.want {
			t.Errorf("case %d (%s): %s, want %s", i, c.ty, got, c.want)
		}
	}
}

func TestValidatePrimitives(t *testing.T) {
	m := model(t, doc(`"b":"bool","c":"char","st":"string"`))
	b2 := words(0, 0, 16, 2, 0)
	b2[16], b2[17] = 'h', 'i'
	bad := words(0, 0, 16, 2, 0)
	bad[16], bad[17] = 'h', 0xff
	checkValidate(t, m, []validateCase{
		{"b", nil, 0, "out_of_bounds 0"},
		{"b", make([]byte, 9), 8, "ok"},
		{"b", []byte{0, 0, 0, 0, 0, 0, 0, 0, 2}, 8, "bad_bool 8"},
		{"b", make([]byte, 9), 0, "overlap 0"},
		{"b", make([]byte, 9), 9, "out_of_bounds 9"},
		{"b", make([]byte, 9), math.MaxUint32, fmt.Sprintf("out_of_bounds %d", uint32(math.MaxUint32))},
		{"c", words(0, 0, 0xd800), 8, "bad_char 8"},
		{"c", words(0, 0, 0x10ffff), 9, "misaligned 9"},
		{"c", words(0, 0, 0x10ffff), 8, "ok"},
		{"st", b2, 8, "ok"},
		{"st", bad, 8, "bad_utf8 16"},
		{"st", words(0, 0, 16, 1<<28, 0), 8, "too_large 8"},
		{"st", words(0, 0, math.MaxUint32, 2), 8, fmt.Sprintf("out_of_bounds %d", uint32(math.MaxUint32))},
		{"st", words(0, 0, 4, 2), 8, "overlap 4"},
	})
}

func TestValidateLists(t *testing.T) {
	m := model(t, doc(`"lu":{"$type":"list","of":"u32"},"lb":{"$type":"list","of":"bool"},
        "fixed":{"$type":"list","of":"bool","len":3}`))
	checkValidate(t, m, []validateCase{
		{"lu", words(0, 0, 16, 2, 7, 9), 8, "ok"},
		{"lu", words(0, 0, 16, math.MaxUint32), 8, "too_large 8"},
		{"lu", words(0, 0, 18, 1, 0, 0), 8, "misaligned 18"},
		{"lb", words(0, 0, 16, 2, 0x0201), 8, "bad_bool 17"},
		{"fixed", []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 5}, 8, "bad_bool 10"},
	})
}

func flagNames(n int) string {
	fs := make([]string, n)
	for i := range fs {
		fs[i] = fmt.Sprintf(`"f%d"`, i)
	}
	return strings.Join(fs, ",")
}

func TestValidateRecordsVariantsFlags(t *testing.T) {
	m := model(t, doc(`"rec":{"$type":"record","a":"bool","b":"char"},"var":{"$type":"variant","x":null,"y":"char"},
        "fl":{"$type":"flags","flags":[`+flagNames(9)+`]},"fl32":{"$type":"flags","flags":[`+flagNames(32)+`]}`))
	n := node(t, m, "var")
	if v, _ := n.Shape().Variant(); v.DiscSize() != 1 || n.Align() != 4 {
		t.Errorf("var: disc %d, payload at %d", v.DiscSize(), n.Align())
	}
	checkValidate(t, m, []validateCase{
		{"rec", words(0, 0, 1, 0xdfff), 8, "bad_char 12"},
		{"rec", words(0, 0, 2, 0xdfff), 8, "bad_bool 8"},
		{"var", words(0, 0, 0, 0xd800), 8, "ok"},
		{"var", words(0, 0, 1, 0xd800), 8, "bad_char 12"},
		{"var", words(0, 0, 2, 0), 8, "bad_discriminant 8"},
		{"fl", words(0, 0, 0x1ff), 8, "ok"},
		{"fl", words(0, 0, 0x200), 8, "bad_flags 8"},
		{"fl32", words(0, 0, math.MaxUint32), 8, "ok"},
	})
}

// TestValidateWideEnum checks the widest enum, 2^16 cases. Its last case fills the 2-byte
// discriminant.
func TestValidateWideEnum(t *testing.T) {
	labels := make([]string, 65536)
	for i := range labels {
		labels[i] = fmt.Sprintf(`"e%d"`, i)
	}
	m := model(t, doc(`"t":{"$type":"enum","cases":[`+strings.Join(labels, ",")+`]}`))
	checkValidate(t, m, []validateCase{
		{"t", words(0, 0, 65535), 8, "ok"},
	})
}

func TestValidateBoxes(t *testing.T) {
	m := model(t, doc(`"bx":{"$type":"box","of":"char"},"opt":{"$type":"option","of":{"$type":"box","of":"char"}}`))
	if n := node(t, m, "opt"); n.Size() != 8 {
		t.Errorf("opt is %d bytes", n.Size())
	}
	checkValidate(t, m, []validateCase{
		{"bx", words(0, 0, 0), 8, "null_box 8"},
		{"bx", words(0, 0, 12, 0x41), 8, "ok"},
		{"bx", words(0, 0, 8), 8, "overlap 8"},
		{"opt", words(0, 0, 0, 0), 8, "ok"},
		{"opt", words(0, 0, 2, 0), 8, "bad_discriminant 8"},
		{"opt", words(0, 0, 1, 16, 0xd800), 8, "bad_char 16"},
		{"opt", words(0, 0, 1, 17, 0, 0), 8, "misaligned 17"},
	})
}

// maxDepth is how many levels deep a value nests (spec/layout.md Validation).
const maxDepth = 64

// These are chains of values longer than the stack could hold. bx = box<option<box<...>>> is no
// level at any length. node = record{v: u32, next: option<box<node>>} and t = list<t> with one
// element each are a level a link, and fail at the region root past level 64.
func TestValidateDeepChains(t *testing.T) {
	m := model(t, doc(`"bx":{"$type":"box","of":{"$type":"option","of":"bx"}},
        "node":{"$type":"record","v":"u32","next":{"$type":"option","of":{"$type":"box","of":"node"}}},
        "t":{"$type":"list","of":"t"}`))
	bx := []uint32{0, 0, 12}
	for i := range uint32(10_000) {
		bx = append(bx, 1, 20+i*8)
	}
	nodes := func(n uint32) []byte {
		w := []uint32{0, 0}
		for i := range n - 1 {
			w = append(w, 0, 1, 8+(i+1)*12)
		}
		return words(append(w, 0, 0, 0)...)
	}
	// Each list but the last holds the next.
	lists := func(n uint32) []byte {
		w := []uint32{0, 0}
		for i := range n - 1 {
			w = append(w, (i+2)*8, 1)
		}
		return words(append(w, 8, 0)...)
	}
	checkValidate(t, m, []validateCase{
		{"bx", words(append(bx, 0, 0)...), 8, "ok"},
		{"node", nodes(maxDepth), 8, "ok"},
		{"node", nodes(maxDepth + 1), 8, fmt.Sprintf("depth_limit %d", 8+maxDepth*12)},
		{"t", lists(maxDepth), 8, "ok"},
		{"t", lists(maxDepth + 1), 8, fmt.Sprintf("depth_limit %d", 8+maxDepth*8)},
	})
}

// a0 = list<a1, 1>, ..., ending in bool, is the most levels a type can have.
func TestValidateDeepFixedLists(t *testing.T) {
	decls := make([]string, maxDepth)
	for i := range decls {
		of := fmt.Sprintf("a%d", i+1)
		if i+1 == maxDepth {
			of = "bool"
		}
		decls[i] = fmt.Sprintf(`"a%d":{"$type":"list","of":"%s","len":1}`, i, of)
	}
	m := model(t, doc(strings.Join(decls, ",")))
	if h := node(t, m, "a0").Height(); h != maxDepth {
		t.Errorf("a0 has height %d", h)
	}
	checkValidate(t, m, []validateCase{{"a0", []byte{0, 0, 0, 0, 0, 0, 0, 0, 2}, 8, "bad_bool 8"}})
}

const linkTypes = `"link":{"$type":"record","v":"u32","s":"string","next":{"$type":"option","of":{"$type":"box","of":"link"}}},
        "strs":{"$type":"list","of":"string"}`

// These are pointers that alias, overlap their holder, or wrap a 32-bit multiply.
func TestValidateAliasing(t *testing.T) {
	m := model(t, doc(linkTypes))
	hi := func(ws ...uint32) []byte { return append(words(ws...), 'h', 'i') }
	far := func(ptr uint32) []byte {
		w := make([]uint32, 80)
		w[2], w[3], w[4], w[5], w[64], w[65], w[75] = 300, 2, ptr, 2, 8, 2, 0x69686968
		return words(w...)
	}
	checkValidate(t, m, []validateCase{
		{"link", hi(0, 0, 0, 28, 2, 0, 0), 8, "ok"},
		{"link", hi(0, 0, 0, 8, 2, 0, 0), 8, "overlap 8"},
		{"link", hi(0, 0, 0, 28, 2, 1, 8), 8, "overlap 8"},
		{"link", hi(0, 0, 0, 28, 2, 1, 9), 8, "misaligned 9"},
		{"strs", hi(0, 0, 16, 2, 32, 2, 32, 2), 8, "overlap 32"},
		{"strs", hi(0, 0, 32, 2, 32, 2, 8, 2), 24, "overlap 32"},
		{"strs", far(302), 256, "ok"},
		{"strs", far(301), 256, "overlap 301"},
		{"strs", far(256), 256, "overlap 256"},
		{"strs", words(0, 0, 8, 1<<29), 8, "too_large 8"},
	})
}

// Validate returns an error rather than panic, whatever the bytes, and whatever validates also
// copies to a value that validates.
func FuzzValidate(f *testing.F) {
	m := model(f, doc(linkTypes+","+richTypes))
	f.Add(make([]byte, 64), uint32(8))
	src, _ := richValue(f, m)
	f.Add(src.Arena.Bytes(), src.Offset)
	f.Add(append(words(0, 0, 0, 28, 4, 0, 0), "seed"...), uint32(8))
	f.Fuzz(func(t *testing.T, buf []byte, off uint32) {
		for ty := range (layout.Layout{VIEW: m.Layout}).Types().Len() {
			v := laze.Value{Type: typeAt(m, ty), View: view(buf, off)}
			if err := laze.Validate(lazetest.Arena(), v); err != nil {
				continue
			}
			moved := lazetest.Must(lazetest.Copy(lazetest.Arena(), v))
			if err := laze.Validate(lazetest.Arena(), moved); err != nil {
				t.Fatalf("copy of a valid %d is invalid: %v", ty, err)
			}
			if again := lazetest.Must(lazetest.Copy(lazetest.Arena(), moved)); !bytes.Equal(again.View.Arena.Bytes(), moved.View.Arena.Bytes()) {
				t.Fatalf("copy of a copy of %d differs: canonical bytes are a fixed point", ty)
			}
		}
	})
}

// BenchmarkValidatePad validates a small value alone in its arena, and after 16 MiB of other bytes.
func BenchmarkValidatePad(b *testing.B) {
	m := model(b, doc(linkTypes+","+richTypes))
	src, _ := richValue(b, m)
	for _, pad := range []uint32{0, 16 << 20} {
		b.Run(fmt.Sprintf("pad=%d", pad), func(b *testing.B) {
			a := laze.NewArena(make([]byte, pad+1<<20), 0)
			if pad > 0 {
				lazetest.Must(a.New(pad, 1))
			}
			v := lazetest.Must(lazetest.Copy(a, laze.Value{Type: lookup(b, m, "rich"), View: src}))
			work := lazetest.Arena()
			for b.Loop() {
				if err := laze.Validate(work, v); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkValidateEmbedded validates the meta schema and layout.json's layout.
func BenchmarkValidateEmbedded(b *testing.B) {
	for _, c := range []struct {
		name string
		v    laze.Value
	}{
		{"meta", laze.Value{Type: meta.TypeSchema, View: meta.Compiled.Schema}},
		{"layout", laze.Value{Type: layout.TypeLayout, View: layout.Compiled.Layout}},
	} {
		b.Run(c.name, func(b *testing.B) {
			work := lazetest.Arena()
			for b.Loop() {
				if err := laze.Validate(work, c.v); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A value laid out upward, then one region below it, needs no more than 2 bits a byte.
func TestValidateTwoBitsAByte(t *testing.T) {
	m := model(t, doc(`"t":{"$type":"list","of":"string","len":5}`))
	// The list is in block 8 of 64 bytes, its strings in blocks 9, 10, 11 and 15, then in block 7.
	ws := make([]uint32, 16*16)
	for i, block := range []uint32{9, 10, 11, 15, 7} {
		ws[8*16+2*i], ws[8*16+2*i+1] = 64*block, 64
	}
	v := laze.Value{Type: lookup(t, m, "t"), View: view(words(ws...), 8*64)}
	a := laze.NewArena(make([]byte, laze.Reserved+4*16*16/4+64), 0)
	if err := laze.Validate(a, v); err != nil {
		t.Fatal(err)
	}
	if size, span, err := v.Type.Measure(a, v.View.Arg()); err != nil || size != 40+5*64 || span != 9*64 {
		t.Errorf("Measure = %d, %d, %v, want %d, %d", size, span, err, 40+5*64, 9*64)
	}
}
