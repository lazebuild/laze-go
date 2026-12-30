package lazewasm_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/valid"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazewasm"
)

// link builds the package of the document doc, which uses no other.
func link(t *testing.T, doc string) *laze.Linked {
	t.Helper()
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestContained runs laze/conformance/abi/contained.json.
func TestContained(t *testing.T) {
	var suite struct {
		Schema string
		Cases  []struct {
			Name, Type, JSON, Bytes, Error string
			Off                            uint32
			Contained                      bool
		}
	}
	lazetest.ReadSuite(t, "abi/contained.json", &suite)
	l := link(t, suite.Schema)
	var work laze.Arena
	for _, c := range suite.Cases {
		ty, ok := l.Lookup(c.Type)
		if !ok {
			t.Fatalf("%s: no type %s", c.Name, c.Type)
		}
		var v laze.Value
		if c.JSON != "" {
			var a laze.Arena
			var err error
			if v, err = new(lazejson.Codec).Unmarshal(ty, []byte(c.JSON), &a); err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
		} else {
			b, err := hex.DecodeString(c.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			a := laze.MakeArena(b, uint32(len(b)))
			v = laze.Value{Type: ty, View: laze.View{Arena: &a, Offset: c.Off}}
		}
		contained, err := valid.IsContained(ty.Linked, ty.Index, v.View.Arena.Bytes(), v.View.Offset, (*arena.Arena)(&work))
		switch {
		case c.Error != "":
			if err == nil || err.Error() != c.Error {
				t.Errorf("%s: %v, want %s", c.Name, err, c.Error)
			}
		case err != nil:
			t.Errorf("%s: %v", c.Name, err)
		case contained != c.Contained:
			t.Errorf("%s: contained %v, want %v", c.Name, contained, c.Contained)
		}
	}
}

// TestRegionAppend checks that code of an import that appends to a text it is given does not write over the
// guest's memory.
func TestRegionAppend(t *testing.T) {
	mem := []byte("a guest's memory")
	b, err := lazewasm.Region(mem, 2, 5)
	if _ = append(b, "XXX"...); err != nil || string(b) != "guest" || string(mem) != "a guest's memory" {
		t.Errorf("%q, %v, and the memory is %q", b, err, mem)
	}
}

// TestSignatures runs laze/conformance/abi/signatures.json.
func TestSignatures(t *testing.T) {
	var suite struct {
		Schema, Interface, Module string
		Cases                     []struct {
			Member, Export, Result string
			Params                 []string
			Memory                 bool
		}
	}
	lazetest.ReadSuite(t, "abi/signatures.json", &suite)
	x, ok := link(t, suite.Schema).Interface(suite.Interface)
	if !ok {
		t.Fatalf("no interface %s", suite.Interface)
	}
	if m := lazewasm.ModuleName(x); m != suite.Module {
		t.Errorf("module %s, want %s", m, suite.Module)
	}
	for _, c := range suite.Cases {
		j, ok := x.Member(c.Member)
		if !ok {
			t.Fatalf("no member %s", c.Member)
		}
		if e := lazewasm.ExportName(x, j); e != c.Export {
			t.Errorf("%s: export %s, want %s", c.Member, e, c.Export)
		}
		var params []string
		for p := range x.Params(j) {
			for _, v := range lazewasm.Params(x.ParamType(j, p)) {
				params = append(params, v.String())
			}
		}
		result, memory := "", false
		if ty, ok := x.MemberType(j); ok {
			result, memory = lazewasm.Result(ty).String(), ty.ArgKind() != laze.ArgScalar
		}
		if !slices.Equal(params, c.Params) && len(params)+len(c.Params) > 0 || result != c.Result || memory != c.Memory {
			t.Errorf("%s: %v -> %q, memory %v; want %v -> %q, memory %v", c.Member, params, result, memory, c.Params, c.Result, c.Memory)
		}
	}
}

// guest is a guest that holds what it is given and whose funcs do nothing.
type guest struct {
	mem   [64]byte
	calls int
}

func (g *guest) Memory() []byte { return g.mem[:] }

func (g *guest) Realloc(context.Context, uint32, uint32, uint32, uint32) (uint32, error) {
	return 0, nil
}

func (g *guest) Func(context.Context, laze.Interface, uint32, []uint64) (uint64, error) {
	g.calls++
	return 0, nil
}

// TestBadText checks that text that is not UTF-8 fails its call before the guest, which would trap,
// so the instance takes later calls.
func TestBadText(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case",
		"i":{"$type":"interface","f":{"$type":"func","params":{"x":"string"}}}}`).Interface("i")
	g := new(guest)
	h := lazewasm.NewHost(g)
	call := func(text string) error {
		_, err := h.Call(context.Background(), x, 0, []laze.Arg{{Kind: laze.ArgText, Bytes: []byte(text)}}, &laze.Call{Out: new(laze.Arena)})
		return err
	}
	if err := call("a\xff"); err == nil || g.calls != 0 {
		t.Errorf("text that is not UTF-8: %v after %d calls", err, g.calls)
	}
	if err := call("a"); err != nil || g.calls != 1 {
		t.Errorf("the next call: %v after %d calls", err, g.calls)
	}
}

// TestLowerShared checks that a value whose strings share memory fails, whatever comes after them.
func TestLowerShared(t *testing.T) {
	l := link(t, `{"$schema":"laze:schema","$package":"example:case","texts":{"$type":"record","a":"string","b":"string","c":"string"}}`)
	ty, _ := l.Lookup("texts")
	for _, c := range []uint32{33, 1 << 31} {
		b := make([]byte, laze.Reserved, 34)
		for _, w := range []uint32{32, 1, 32, 1, c, 1} {
			b = binary.LittleEndian.AppendUint32(b, w)
		}
		b = append(b, "ab"...)
		var work, cp laze.Arena
		a := laze.MakeArena(b, uint32(len(b)))
		_, err := lazewasm.Lower(ty, laze.Arg{Kind: laze.ArgValue, Value: laze.View{Arena: &a, Offset: laze.Reserved}}, &work, &cp)
		if want := "call_failed: an argument is not valid: overlap at offset 32"; fmt.Sprint(err) != want {
			t.Errorf("c at %d: %v, want %s", c, err, want)
		}
	}
}
