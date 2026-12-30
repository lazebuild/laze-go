package laze_test

import (
	"encoding/hex"
	"fmt"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// valueCase is a case of laze/conformance/values, which its README.md describes.
type valueCase struct {
	Schema  int
	Type    string
	Arena   string
	Root    uint32
	Invalid *struct {
		Code string
		Off  uint32
	}
	Copy struct {
		ArenaBefore string
		Arena       string
		Root        uint32
	}
}

// readValues returns the cases of the values suite and the models of its schemas.
func readValues(t testing.TB) ([]valueCase, []*laze.Linked) {
	var schemas struct{ Schemas []string }
	var cases struct{ Cases []valueCase }
	lazetest.ReadSuite(t, "values/schemas.json", &schemas)
	lazetest.ReadSuite(t, "values/cases.json", &cases)
	models := make([]*laze.Linked, len(schemas.Schemas))
	for i, s := range schemas.Schemas {
		models[i] = model(t, s)
	}
	return cases.Cases, models
}

func TestValuesSuite(t *testing.T) {
	cases, models := readValues(t)
	var errs []string
	for i, c := range cases {
		got, want := "ok", "ok"
		src, err := lookup(t, models[c.Schema], c.Type).Open(lazetest.Arena(), view(lazetest.Unhex(t, c.Arena), c.Root))
		if err != nil {
			got = err.Error()
		}
		if c.Invalid != nil {
			want = (&laze.ValidateError{Code: c.Invalid.Code, Offset: c.Invalid.Off}).Error()
		}
		if got != want {
			errs = append(errs, fmt.Sprintf("case %d (%s): validate %s, want %s", i, c.Type, got, want))
			continue
		}
		if c.Invalid != nil {
			continue
		}
		before := lazetest.Unhex(t, c.Copy.ArenaBefore)
		a := lazetest.Arena()
		if len(before) > laze.Reserved {
			lazetest.Must(a.NewBytes(before[laze.Reserved:]))
		}
		to := lazetest.Must(src.Type.New(a))
		if err := src.Type.CopyAt(to, src.Arg); err != nil {
			t.Fatal(err)
		}
		moved := to.Offset
		if have := hex.EncodeToString(a.Bytes()); moved != c.Copy.Root || have != c.Copy.Arena {
			errs = append(errs, fmt.Sprintf("case %d (%s): copy to %d %s, want %d %s", i, c.Type, moved, have, c.Copy.Root, c.Copy.Arena))
		}
	}
	lazetest.Report(t, "value", len(cases), errs)
}

func BenchmarkValidate(b *testing.B) {
	cases, models := readValues(b)
	var vs []laze.Value
	for _, c := range cases {
		if c.Invalid == nil {
			vs = append(vs, lookup(b, models[c.Schema], c.Type).At(view(lazetest.Unhex(b, c.Arena), c.Root)))
		}
	}
	b.Run("validate", func(b *testing.B) {
		work := lazetest.Arena()
		for b.Loop() {
			for _, v := range vs {
				if err := laze.Validate(work, v); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
	b.Run("copy", func(b *testing.B) {
		a := lazetest.Arena()
		for b.Loop() {
			for _, v := range vs {
				a.Reset()
				lazetest.Copy(a, v)
			}
		}
	})
}
