package lazejson_test

import (
	"bytes"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

type stdSmall struct {
	ID     uint32  `json:"id"`
	Name   string  `json:"name"`
	Active bool    `json:"active"`
	Score  float64 `json:"score"`
}

type stdWide struct {
	F00 uint32  `json:"f00"`
	F01 string  `json:"f01"`
	F02 bool    `json:"f02"`
	F03 float64 `json:"f03"`
	F04 int64   `json:"f04"`
	F05 uint32  `json:"f05"`
	F06 string  `json:"f06"`
	F07 bool    `json:"f07"`
	F08 float64 `json:"f08"`
	F09 int64   `json:"f09"`
	F10 uint32  `json:"f10"`
	F11 string  `json:"f11"`
	F12 bool    `json:"f12"`
	F13 float64 `json:"f13"`
	F14 int64   `json:"f14"`
	F15 uint32  `json:"f15"`
	F16 string  `json:"f16"`
	F17 bool    `json:"f17"`
	F18 float64 `json:"f18"`
	F19 int64   `json:"f19"`
	F20 uint32  `json:"f20"`
	F21 string  `json:"f21"`
	F22 bool    `json:"f22"`
	F23 float64 `json:"f23"`
	F24 int64   `json:"f24"`
	F25 uint32  `json:"f25"`
	F26 string  `json:"f26"`
	F27 bool    `json:"f27"`
	F28 float64 `json:"f28"`
	F29 int64   `json:"f29"`
	F30 uint32  `json:"f30"`
	F31 string  `json:"f31"`
	F32 bool    `json:"f32"`
	F33 float64 `json:"f33"`
	F34 int64   `json:"f34"`
	F35 uint32  `json:"f35"`
	F36 string  `json:"f36"`
	F37 bool    `json:"f37"`
	F38 float64 `json:"f38"`
	F39 int64   `json:"f39"`
}

// stdS64 is laze's s64 JSON form: a number up to 2^53 - 1 in magnitude, a string beyond.
type stdS64 int64

const stdSafe = 1<<53 - 1

func (s stdS64) MarshalJSON() ([]byte, error) {
	if -stdSafe <= s && s <= stdSafe {
		return strconv.AppendInt(nil, int64(s), 10), nil
	}
	return strconv.AppendQuote(nil, strconv.FormatInt(int64(s), 10)), nil
}

func (s *stdS64) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		b = b[1 : len(b)-1]
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	*s = stdS64(n)
	return err
}

func (s stdS64) MarshalJSONTo(e *jsontext.Encoder) error {
	var buf [24]byte
	if -stdSafe <= s && s <= stdSafe {
		return e.WriteValue(strconv.AppendInt(buf[:0], int64(s), 10))
	}
	return e.WriteToken(jsontext.String(strconv.FormatInt(int64(s), 10)))
}

func (s *stdS64) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	v, err := d.ReadValue()
	if err != nil {
		return err
	}
	return s.UnmarshalJSON(v)
}

type stdWorkload struct {
	name, file string
	zero       func() any
}

var stdWorkloads = []stdWorkload{
	{"small record", "small.json", func() any { return new(stdSmall) }},
	{"40 fields, in order", "wide.json", func() any { return new(stdWide) }},
	{"40 fields, shuffled", "wide-shuffled.json", func() any { return new(stdWide) }},
	{"10k small records", "smalls.json", func() any { return new([]stdSmall) }},
	{"10k strings", "strs.json", func() any { return new([]string) }},
	{"10k f64", "f64s.json", func() any { return new([]float64) }},
	{"10k s64", "s64s.json", func() any { return new([]stdS64) }},
}

// BenchmarkJSONStd runs the struct workloads of BenchmarkJSON through encoding/json (v1) and
// encoding/json/v2 into struct types with field tags, for comparison. Decoding reuses one value,
// encoding one buffer.
func BenchmarkJSONStd(b *testing.B) {
	for _, w := range stdWorkloads {
		in, err := os.ReadFile(filepath.Join(benchDir, w.file))
		if err != nil {
			b.Fatal(err)
		}
		codecs := []struct {
			name      string
			unmarshal func([]byte, any) error
			marshal   func(*bytes.Buffer, any) error
		}{
			{"v1", jsonv1.Unmarshal, func(buf *bytes.Buffer, v any) error {
				return jsonv1.NewEncoder(buf).Encode(v)
			}},
			{"v2", func(in []byte, v any) error { return jsonv2.Unmarshal(in, v) },
				func(buf *bytes.Buffer, v any) error { return jsonv2.MarshalWrite(buf, v) }},
		}
		for _, c := range codecs {
			b.Run("decode/"+c.name+"/"+w.name, func(b *testing.B) {
				v := w.zero()
				b.SetBytes(int64(len(in)))
				b.ReportAllocs()
				for b.Loop() {
					if err := c.unmarshal(in, v); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("encode/"+c.name+"/"+w.name, func(b *testing.B) {
				v := w.zero()
				if err := c.unmarshal(in, v); err != nil {
					b.Fatal(err)
				}
				var buf bytes.Buffer
				buf.Grow(2 * len(in))
				b.SetBytes(int64(len(in)))
				b.ReportAllocs()
				for b.Loop() {
					buf.Reset()
					if err := c.marshal(&buf, v); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
