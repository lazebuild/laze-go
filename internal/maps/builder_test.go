package maps

import (
	"bytes"
	"encoding/json"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
)

// op is one staged entry: the index of its key in a field's keys, and its value.
type op struct{ k, v uint8 }

// field builds one map field of Keys from ops: by its builder, and as the JSON member text of the
// last-wins object in first-seen key order.
type field struct {
	name  string
	build func(a *laze.Arena, x Keys, ops []op)
	text  func(ops []op) string
}

func scalarField[K comparable, M any, B any, PB interface {
	*B
	Set(K, uint8) error
	Finish() (M, error)
}](name string, keys []K, text func(K) string, build func(*laze.Arena) B, set func(Keys, M)) field {
	return field{
		name: name,
		build: func(a *laze.Arena, x Keys, ops []op) {
			b := build(a)
			for _, o := range ops {
				lazetest.Check(PB(&b).Set(keys[int(o.k)%len(keys)], o.v))
			}
			set(x, lazetest.Must(PB(&b).Finish()))
		},
		text: func(ops []op) string {
			return object(ops, len(keys), func(i int) string { return text(keys[i]) }, strconv.Itoa)
		},
	}
}

// object returns the JSON object of ops' last value per key, in first-seen key order.
func object(ops []op, n int, key func(int) string, value func(int) string) string {
	var order []int
	last := map[int]uint8{}
	for _, o := range ops {
		i := int(o.k) % n
		if _, ok := last[i]; !ok {
			order = append(order, i)
		}
		last[i] = o.v
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for j, i := range order {
		if j > 0 {
			b.WriteByte(',')
		}
		q, _ := json.Marshal(key(i))
		b.Write(q)
		b.WriteByte(':')
		b.WriteString(value(int(last[i])))
	}
	b.WriteByte('}')
	return b.String()
}

func itoa[K int8 | int16 | int32 | int64](k K) string { return strconv.FormatInt(int64(k), 10) }

func utoa[K uint8 | uint16 | uint32 | uint64](k K) string { return strconv.FormatUint(uint64(k), 10) }

var strKeys = []string{"", "a", "ab", "abc", "abd", "b", "\u007f", "\u0080", "é", "日本", "日本語", "\U0010ffff"}

var fields = []field{
	scalarField("b", []bool{false, true}, strconv.FormatBool, BuildBoolUint8Map, Keys.SetB),
	scalarField("s8", []int8{math.MinInt8, -2, -1, 0, 1, math.MaxInt8}, itoa, BuildInt8Uint8Map, Keys.SetS8),
	scalarField("u8", []uint8{0, 1, 0x7f, 0x80, math.MaxUint8}, utoa, BuildUint8Uint8Map, Keys.SetU8),
	scalarField("s16", []int16{math.MinInt16, -256, -1, 0, 255, math.MaxInt16}, itoa, BuildInt16Uint8Map, Keys.SetS16),
	scalarField("u16", []uint16{0, 0xff, 0x100, 0x7fff, 0x8000, math.MaxUint16}, utoa, BuildUint16Uint8Map, Keys.SetU16),
	scalarField("s32", []int32{math.MinInt32, -1 << 16, -1, 0, 1 << 16, math.MaxInt32}, itoa, BuildInt32Uint8Map, Keys.SetS32),
	scalarField("u32", []uint32{0, 1, 1<<31 - 1, 1 << 31, math.MaxUint32}, utoa, BuildUint32Uint8Map, Keys.SetU32),
	scalarField("s64", []int64{math.MinInt64, -1 << 32, -1, 0, 1 << 32, math.MaxInt64}, itoa, BuildInt64Uint8Map, Keys.SetS64),
	scalarField("u64", []uint64{0, 1, 1<<63 - 1, 1 << 63, math.MaxUint64}, utoa, BuildUint64Uint8Map, Keys.SetU64),
	scalarField("c", []rune{0, 'a', 0x7f, 0x80, 0xd7ff, 0xe000, 0xffff, 0x10ffff}, func(r rune) string { return string(r) }, BuildRuneUint8Map, Keys.SetC),
	scalarField("s", strKeys, func(s string) string { return s }, BuildStringUint8Map, Keys.SetS),
	{
		name: "r",
		build: func(a *laze.Arena, x Keys, ops []op) {
			b := BuildStringKeysRItem1Map(a)
			for _, o := range ops {
				lazetest.Must(b.Insert(strKeys[int(o.k)%len(strKeys)])).SetN(o.v)
			}
			x.SetR(lazetest.Must(b.Finish()))
		},
		text: func(ops []op) string {
			return object(ops, len(strKeys), func(i int) string { return strKeys[i] },
				func(v int) string { return `{"n":` + strconv.Itoa(v) + `}` })
		},
	},
}

// checkBuilt builds Keys from ops by builders and by decoding the last-wins JSON, and checks their
// copies are equal bytes and valid.
func checkBuilt(t *testing.T, ops []op) {
	a := lazetest.Arena()
	built := lazetest.Must(NewKeys(a))
	var doc bytes.Buffer
	doc.WriteByte('{')
	for i, f := range fields {
		f.build(a, built, ops)
		if i > 0 {
			doc.WriteByte(',')
		}
		doc.WriteString(`"` + f.name + `":` + f.text(ops))
	}
	doc.WriteByte('}')
	decoded, err := lazejson.Unmarshal(lazetest.Arena(), laze.Value{Type: TypeKeys}, bytes.NewReader(doc.Bytes()))
	if err != nil {
		t.Fatalf("%s: %v", doc.Bytes(), err)
	}
	if err := laze.Validate(lazetest.Arena(), built); err != nil {
		t.Fatalf("built: %v", err)
	}
	want := lazetest.Must(lazetest.Copy(lazetest.Arena(), decoded)).View.Arena.Bytes()
	if got := lazetest.Must(lazetest.Copy(lazetest.Arena(), built.VALUE())).View.Arena.Bytes(); !bytes.Equal(got, want) {
		t.Fatalf("ops %v: built differs from decoding %s", ops, doc.Bytes())
	}
}

func opsOf(b []byte) []op {
	ops := make([]op, len(b)/2)
	for i := range ops {
		ops[i] = op{b[2*i], b[2*i+1]}
	}
	return ops
}

func TestBuilderProperty(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 200 {
		b := make([]byte, 2*r.IntN(40))
		for i := range b {
			b[i] = byte(r.Uint32())
		}
		checkBuilt(t, opsOf(b))
	}
}

func FuzzBuilder(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 1, 0, 2})
	f.Add([]byte{5, 1, 3, 2, 1, 3, 3, 4, 0, 5})
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 512 {
			return
		}
		checkBuilt(t, opsOf(b))
	})
}

// TestBuilderMapRepeat drops an entry with a view value, whole, to a repeated key.
func TestBuilderMapRepeat(t *testing.T) {
	a := lazetest.Arena()
	x := lazetest.Must(NewKeys(a))
	b := BuildStringKeysRItem1Map(a)
	lazetest.Must(b.Insert("b")).SetN(1)
	lazetest.Must(b.Insert("a")).SetN(2)
	lazetest.Must(b.Insert("b"))
	x.SetR(lazetest.Must(b.Finish()))
	var got []uint8
	for _, e := range x.R().All() {
		got = append(got, e.Value().N())
	}
	if !slices.Equal(got, []uint8{2, 0}) {
		t.Errorf("values %v, want [2 0]", got)
	}
}

func TestBuilderMapAllocs(t *testing.T) {
	a := lazetest.Arena()
	run := func() {
		a.Reset()
		x, _ := NewKeys(a)
		b := BuildStringUint8Map(a)
		for i := range 1000 {
			b.Set(strKeys[(i*7)%len(strKeys)], uint8(i))
		}
		m, _ := b.Finish()
		x.SetS(m)
	}
	run()
	if n := testing.AllocsPerRun(10, run); n != 0 {
		t.Errorf("%v allocs", n)
	}
}

// BenchmarkMap10k builds a 10k-entry string-keyed map in shuffled order, by builder and by
// decoding.
func BenchmarkMap10k(b *testing.B) {
	r := rand.New(rand.NewPCG(5, 6))
	keys := make([]string, 10000)
	for i := range keys {
		keys[i] = "k" + strconv.Itoa(i)
	}
	r.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	var doc bytes.Buffer
	doc.WriteString(`{"b":{},"s8":{},"u8":{},"s16":{},"u16":{},"s32":{},"u32":{},"s64":{},"u64":{},"c":{},"r":{},"s":{`)
	for i, k := range keys {
		if i > 0 {
			doc.WriteByte(',')
		}
		doc.WriteString(`"` + k + `":` + strconv.Itoa(i%256))
	}
	doc.WriteString(`}}`)
	a := lazetest.Arena()
	b.Run("builder", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			a.Reset()
			x, _ := NewKeys(a)
			m := BuildStringUint8Map(a)
			for i, k := range keys {
				m.Set(k, uint8(i))
			}
			s, _ := m.Finish()
			x.SetS(s)
		}
	})
	b.Run("decode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			a.Reset()
			if _, err := lazejson.Unmarshal(a, laze.Value{Type: TypeKeys}, bytes.NewReader(doc.Bytes())); err != nil {
				b.Fatal(err)
			}
		}
	})
}
