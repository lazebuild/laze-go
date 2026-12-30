package laze_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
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

const linkTypes = `"link":{"$type":"record","v":"u32","s":"string","next":{"$type":"option","of":{"$type":"box","of":"link"}}},
        "strs":{"$type":"list","of":"string"}`

// Validate returns an error rather than panic, whatever the bytes, and whatever validates also
// copies to a value that validates.
func FuzzValidate(f *testing.F) {
	m := model(f, doc(linkTypes+","+richTypes))
	f.Add(make([]byte, 64), uint32(8))
	src := richValue(m).View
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
	src := richValue(m)
	for _, pad := range []uint32{0, 16 << 20} {
		b.Run(fmt.Sprintf("pad=%d", pad), func(b *testing.B) {
			a := laze.NewArena(make([]byte, pad+1<<20), 0)
			if pad > 0 {
				lazetest.Must(a.New(pad, 1))
			}
			v := lazetest.Must(lazetest.Copy(a, src))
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

// What a staged element points to is at the other end of its arena. The free bytes between are in no value, so
// Validate and Measure take no more in a larger arena.
func TestValidateStaged(t *testing.T) {
	link := lookup(t, model(t, doc(linkTypes)), "link")
	const size, name = 20, 4 // of a link, and the offset of its string
	for _, n := range []uint32{1 << 10, 1 << 20} {
		a := laze.NewArena(make([]byte, n), 0)
		b := a.Build(size, 4)
		staged := lazetest.Must(b.Append())
		staged.PutStr(name, lazetest.Must(a.NewString("Ada")))
		v := laze.Value{Type: link, View: staged}
		if used, span, err := link.Measure(a, staged.Arg()); err != nil || used != size+3 || span != size+3 {
			t.Errorf("Measure in %d bytes = %d, %d, %v, want %d twice", n, used, span, err, size+3)
		}
		work := laze.NewArena(make([]byte, 64), 0)
		if err := laze.Validate(work, v); err != nil {
			t.Errorf("Validate in 64 bytes, of a value in %d: %v", n, err)
		}
		if err := laze.Validate(a, v); err != nil {
			t.Errorf("Validate in %d bytes: %v", n, err)
		}
		// A string that was dropped is in the free bytes.
		dropped := lazetest.Must(a.NewString("Bob"))
		a.Truncate(dropped.Offset())
		staged.PutStr(name, dropped)
		var bad *laze.ValidateError
		if err := laze.Validate(a, v); !errors.As(err, &bad) || *bad != (laze.ValidateError{Code: "out_of_bounds", Offset: dropped.Offset()}) {
			t.Errorf("Validate of a dropped string: %v, want out_of_bounds at %d", err, dropped.Offset())
		}
	}
}
