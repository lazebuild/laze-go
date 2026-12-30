package lazewasm_test

import (
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/abi"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazewasm"
)

// FuzzGuest calls a hostile guest. Some of what it writes, reads, passes to its imports and gives is as the ABI has it,
// and the rest is random. The code of the caller and of the import misuse the arena too. No call panics, and each
// leaves the arena as a call has to.
func FuzzGuest(f *testing.F) {
	l := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","named":{"$type":"record","n":"u32","s":"string"},
		"r":{"$type":"record","s":"string","l":{"$type":"list","of":"named"},"m":{"$type":"map","key":"string","value":"u32"},"b":{"$type":"option","of":{"$type":"box","of":"named"}}},
		"names":{"$type":"list","of":"string"},"ab":{"$type":"enum","cases":["a","b"]},
		"exports":{"$type":"interface",
			"all":{"$type":"func","params":{"v":"r","s":"string","to":{"$type":"sink","of":"u8"},"values":{"$type":"sink","of":"named"},"from":{"$type":"source","of":"u8"}},"result":"r"},
			"names":{"$type":"func","result":"names"},"enum":{"$type":"func","params":{"b":{"$type":"box","of":"u32"}},"result":"ab"},"text":{"$type":"func","result":"string"}},
		"imports":{"$type":"interface",
			"all":{"$type":"func","params":{"v":"r","s":"string","to":{"$type":"sink","of":"u8"},"values":{"$type":"sink","of":"named"},"from":{"$type":"source","of":"u8"}},"result":"r"},
			"names":{"$type":"func","params":{"n":"names","b":{"$type":"box","of":"named"},"e":"ab"},"result":"names"}}}`, lazetest.NoDocuments))
	exports, _ := l.Interface("exports")
	imports, _ := l.Interface("imports")
	named, _ := l.Lookup("named")
	// lower returns the bytes that the value of type t with a JSON text crosses as.
	lower := func(t laze.Type, text string) []byte {
		v := lazetest.Must(lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: t}, strings.NewReader(text)))
		return lazetest.Must(abi.Lower(t, lazetest.Arena(), lazetest.ArgOf(v)))
	}
	record := lower(exports.ParamType(0, 0), `{"s":"abc","l":[{"n":1,"s":"one"},{"n":2,"s":"two"}],"m":{"a":1,"b":2},"b":{"n":3,"s":"three"}}`)
	put := lower(named, `{"n":4,"s":"four"}`)
	binary.LittleEndian.PutUint32(put, uint32(len(put)))
	// The guest's memory starts with the pairs of its good regions, and then has 16 bytes for what the host gives.
	const (
		recordAt = 8 * iota
		namesAt
		textAt
		boxAt
		putAt
		givenAt
	)
	good := [][]byte{record, lower(imports.ParamType(1, 0), `["a","bc"]`), []byte("hello"), lower(imports.ParamType(1, 1), `{"n":5,"s":"five"}`), put}
	for seed := range uint64(200) {
		f.Add(seed, []byte("\x01\x00\x00\x00\x08"))
	}
	f.Fuzz(func(t *testing.T, seed uint64, text []byte) {
		r := rand.New(rand.NewPCG(seed, 0))
		g := new(importing)
		g.mem = make([]byte, givenAt+16)
		for i, b := range good {
			binary.LittleEndian.PutUint32(g.mem[8*i:], uint32(len(g.mem)))
			binary.LittleEndian.PutUint32(g.mem[8*i+4:], uint32(len(b)))
			g.mem = append(g.mem, b...)
		}
		// at returns n, or now and then a number that may be the offset of something else in the guest's memory.
		at := func(n uint64) uint64 {
			switch r.IntN(60) {
			case 0:
				return uint64(r.Uint32())
			case 1:
				return uint64(len(g.mem) - r.IntN(9))
			case 2:
				return uint64(r.IntN(4))
			case 3:
				return uint64(8 * r.IntN(len(g.mem)/8))
			}
			return n
		}
		// region returns the core params of the region whose pair is at p.
		region := func(p int) (uint64, uint64) {
			return at(uint64(binary.LittleEndian.Uint32(g.mem[p:]))), at(uint64(binary.LittleEndian.Uint32(g.mem[p+4:])))
		}
		scramble := func() {
			for range r.IntN(3) {
				binary.LittleEndian.PutUint32(g.mem[4*r.IntN(len(g.mem)/4):], uint32(at(8)))
			}
			copy(g.mem[r.IntN(len(g.mem)):], text)
		}
		// disturb adds to the arena, and drops what it can.
		a := laze.NewArena(make([]byte, r.IntN(4096)), 1000)
		disturb := func(a *laze.Arena) {
			switch r.IntN(6) {
			case 0:
				a.Reset()
			case 1:
				a.Truncate(uint32(r.IntN(int(a.Len()) + 1)))
			case 2, 3:
				a.NewString("added")
			}
		}
		fails := func() error {
			if disturb(a); r.IntN(6) == 0 {
				return io.ErrClosedPipe
			}
			return nil
		}
		source := readerFunc(func(b []byte) (int, error) {
			if r.IntN(3) == 0 {
				return r.IntN(len(b) + 1), io.EOF
			}
			return r.IntN(len(b) + 1), fails()
		})
		h := lazewasm.NewHost(g)
		impl := host{imports, func(a *laze.Arena, args []laze.Arg) (uint64, error) {
			disturb(a)
			if len(args) == 5 && r.IntN(2) == 0 {
				args[2].Stream.(io.Writer).Write([]byte("hello"))
				args[3].Stream.(laze.Values).Put(lazetest.Must(named.New(lazetest.Arena())))
				args[4].Stream.(io.Reader).Read(make([]byte, 8))
			}
			disturb(a)
			if r.IntN(8) == 0 {
				return uint64(r.IntN(int(a.Len())+1)) | uint64(r.IntN(3))<<32, nil
			}
			// Each import gives back its first argument, which is of the type of its result.
			x, err := imports.ParamType(uint32(5-len(args))/2, 0).Copy(a, args[0])
			return x.Bits, err
		}}
		member := uint32(r.IntN(4))
		g.run = func() (uint64, error) {
			var err error
			for range r.IntN(12) {
				// The export all has the fds, in this order: text, values, source.
				i := uint32(r.IntN(2))
				switch r.IntN(6) {
				case 0, 1:
					_, err = h.FdWrite(g.mem, uint32(at(uint64(lazewasm.FirstPort+i))), uint32(at(uint64(textAt+(putAt-textAt)*i))), 1, uint32(at(givenAt)))
				case 2:
					_, err = h.FdRead(g.mem, uint32(at(lazewasm.FirstPort+2)), uint32(at(textAt)), 1, uint32(at(givenAt)))
				case 3:
					if r.IntN(8) == 0 {
						scramble()
					}
				case 4:
					if member != 0 {
						break
					}
					v, n := region(recordAt)
					s, k := region(textAt)
					_, err = h.Serve(t.Context(), impl, 0, []uint64{v, n, s, k, lazewasm.FirstPort, lazewasm.FirstPort + 1, at(lazewasm.FirstPort + 2), at(givenAt)})
				case 5:
					v, n := region(namesAt)
					b, k := region(boxAt)
					_, err = h.Serve(t.Context(), impl, 1, []uint64{v, n, b, k, at(1), at(givenAt)})
				}
				if err != nil {
					return 0, err
				}
			}
			return at([]uint64{recordAt, namesAt, 1, textAt}[member]), nil
		}
		a.NewString("the caller's")
		before, steps := string(a.Bytes()), a.Steps()
		in := lazetest.Arena()
		v := lazetest.Must(exports.ParamType(0, 0).New(in))
		var args []laze.Arg
		switch member {
		case 0:
			args = []laze.Arg{v.Arg(), lazetest.Must(in.NewString("abc")).Arg(), {Stream: writer(fails)}, {Stream: laze.ValuesFunc(func(laze.View) error { return fails() })}, {Stream: source}}
		case 2:
			args = []laze.Arg{v.Arg()}
		}
		bits, err := laze.Call(context.Background(), a, h.Export(exports), member, args)
		if string(a.Bytes()[:len(before)]) != before || a.Steps() > steps {
			t.Fatal("the caller's values or its steps changed")
		}
		if n := int(a.Len()) - len(before); err != nil && n != 0 {
			t.Fatalf("a failed call leaves %d bytes", n)
		}
		if a := (*arena.Arena)(a); int(a.End()) != len(a.Buf()) {
			t.Fatalf("a call leaves a stack of %d bytes", len(a.Buf())-int(a.End()))
		}
		if ty, _ := exports.MemberType(member); err == nil && ty.Pass() != laze.PassBits {
			to := lazetest.Arena()
			if err := (*arena.Arena)(to).Run(func() error {
				_, err := ty.Result(to, laze.Arg{Arena: a, Bits: bits})
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

type readerFunc func(b []byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }
