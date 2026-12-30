package bookstore

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
)

const rackText = `{"label":"sf","counts":{"a":1,"b":2,"c":3},"dims":[1,2,3],"codes":["internal","notFound"],` +
	`"featured":{"path":"p","isbn":["1","22"],"price":5,"published":true,"edition":2,` +
	`"author":[{"givenName":"Ursula","familyName":"Le Guin"},{"givenName":"","familyName":"X"}]}}`

// str allocates s in a.
func str(a *laze.Arena, s string) laze.String { return lazetest.Must(a.NewString(s)) }

func builtRack(a *laze.Arena) Rack {
	s := lazetest.Must(NewRack(a))
	s.Label().Set(str(a, "sf"))
	counts := BuildStringUint32Map(a)
	lazetest.Check(counts.Set("c", 9))
	lazetest.Check(counts.Set("b", 2))
	lazetest.Check(counts.Set("a", 1))
	lazetest.Check(counts.Set("c", 3))
	s.SetCounts(lazetest.Must(counts.Finish()))
	for i, d := range []uint16{1, 2, 3} {
		s.Dims().Set(uint32(i), d)
	}
	codes := BuildCodeList(a)
	lazetest.Check(codes.Append(CodeInternal))
	b := s.Featured().Init()
	b.SetPath(str(a, "p"))
	isbn := BuildStringList(a)
	lazetest.Check(isbn.Append(str(a, "1")))
	lazetest.Check(isbn.Append(str(a, "22")))
	b.SetIsbn(lazetest.Must(isbn.Finish()))
	lazetest.Check(codes.Append(CodeNotFound))
	s.SetCodes(lazetest.Must(codes.Finish()))
	b.SetPrice(5)
	b.SetPublished(true)
	b.SetEdition(2)
	au := BuildAuthorList(a)
	for _, n := range [][2]string{{"Ursula", "Le Guin"}, {"", "X"}} {
		e := lazetest.Must(au.Append())
		e.SetGivenName(str(a, n[0]))
		e.SetFamilyName(str(a, n[1]))
	}
	b.SetAuthor(lazetest.Must(au.Finish()))
	return s
}

func setRack(a *laze.Arena) Rack {
	s := lazetest.Must(NewRack(a))
	s.Label().Set(str(a, "sf"))
	counts := BuildStringUint32Map(a)
	lazetest.Check(counts.Set("c", 3))
	lazetest.Check(counts.Set("a", 1))
	lazetest.Check(counts.Set("b", 2))
	s.SetCounts(lazetest.Must(counts.Finish()))
	for i, d := range []uint16{1, 2, 3} {
		s.Dims().Set(uint32(i), d)
	}
	codes := lazetest.Must(NewCodeList(a, 2))
	codes.Set(0, CodeInternal)
	codes.Set(1, CodeNotFound)
	s.SetCodes(codes)
	b := s.Featured().Init()
	b.SetPath(str(a, "p"))
	isbn := lazetest.Must(NewStringList(a, 2))
	isbn.Set(0, str(a, "1"))
	isbn.Set(1, str(a, "22"))
	b.SetIsbn(isbn)
	b.SetPrice(5)
	b.SetPublished(true)
	b.SetEdition(2)
	au := lazetest.Must(NewAuthorList(a, 2))
	au.At(0).SetGivenName(str(a, "Ursula"))
	au.At(0).SetFamilyName(str(a, "Le Guin"))
	au.At(1).SetGivenName(str(a, ""))
	au.At(1).SetFamilyName(str(a, "X"))
	b.SetAuthor(au)
	return s
}

// TestBuilders builds a shelf with builders and checks it against the same shelf with its lists
// made by NewXList and Set, and decoded.
func TestBuilders(t *testing.T) {
	decoded, err := lazejson.Unmarshal(lazetest.Arena(), TypeRack, strings.NewReader(rackText))
	if err != nil {
		t.Fatal(err)
	}
	want := lazetest.Must(lazetest.Copy(lazetest.Arena(), decoded)).View.Arena.Bytes()
	for name, s := range map[string]Rack{
		"built": builtRack(lazetest.Arena()),
		"set":   setRack(lazetest.Arena()),
	} {
		if err := laze.Validate(lazetest.Arena(), s.VALUE()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := lazetest.Must(lazetest.Copy(lazetest.Arena(), s.VALUE())).View.Arena.Bytes(); !bytes.Equal(got, want) {
			t.Errorf("%s: copy differs from decoding", name)
		}
		if out, err := lazetest.JSON(s.VALUE()); err != nil || out != rackText {
			t.Errorf("%s: marshals as %s, %v", name, out, err)
		}
	}
}

// TestBuildPastMaxSize builds and copies a shelf in arenas too small for it. An allocation fails
// with ErrTooLarge, and once the arena is large enough the shelf is whole.
func TestBuildPastMaxSize(t *testing.T) {
	want := builtRack(lazetest.Arena()).VALUE()
	size := int(want.View.Arena.Len())
	for name, build := range map[string]func(*laze.Arena) laze.Value{
		"built": func(a *laze.Arena) laze.Value { return builtRack(a).VALUE() },
		"set":   func(a *laze.Arena) laze.Value { return setRack(a).VALUE() },
		"copy":  func(a *laze.Arena) laze.Value { return lazetest.Must(lazetest.Copy(a, want)) },
	} {
		whole := false
		for n := laze.Reserved; n <= 2*size; n++ {
			a := laze.NewArena(make([]byte, n), 0)
			var v laze.Value
			if err := lazetest.Caught(func() { v = build(a) }); err != nil {
				if err != laze.ErrTooLarge || whole || n >= 2*size {
					t.Fatalf("%s: max %d: %v", name, n, err)
				}
				continue
			}
			whole = true
			if err := laze.Validate(lazetest.Arena(), v); err != nil || n < size {
				t.Fatalf("%s: max %d of %d: %v", name, n, size, err)
			}
		}
		if !whole {
			t.Errorf("%s: never fit", name)
		}
	}
}

// TestUnmarshalDuringBuild decodes above an open builder's staged elements, then fails decoding
// past maxSize, and the builder carries on.
func TestUnmarshalDuringBuild(t *testing.T) {
	a := laze.NewArena(make([]byte, 1<<12), 0)
	b := lazetest.Must(NewBook(a))
	au := BuildAuthorList(a)
	lazetest.Must(au.Append()).SetGivenName(str(a, "A"))
	in := strings.NewReader(`{"path":"p","isbn":["x"],"price":1,"published":false,"edition":0,"author":[{"givenName":"g","familyName":"f"}]}`)
	v, err := lazejson.Unmarshal(a, TypeBook, in)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.NewReader(`{"path":"` + strings.Repeat("x", 1<<12) + `"}`)
	var je *lazejson.Error
	if _, err := lazejson.Unmarshal(a, TypeBook, big); !errors.As(err, &je) || je.Code != "too_large" {
		t.Fatalf("big: %v", err)
	}
	lazetest.Must(au.Append()).SetFamilyName(str(a, "B"))
	b.SetAuthor(lazetest.Must(au.Finish()))
	if err := laze.Validate(lazetest.Arena(), b.VALUE()); err != nil {
		t.Fatal(err)
	}
	if err := laze.Validate(lazetest.Arena(), v); err != nil {
		t.Fatal(err)
	}
	if got := authors(b); len(got) != 2 || got[0] != "A " || got[1] != " B" {
		t.Errorf("authors %q", got)
	}
}

// TestStagedValue checks that a staged element is a value before Finish, and a book allocated while a
// builder that staged nothing was dropped.
func TestStagedValue(t *testing.T) {
	a := lazetest.Arena()
	b := lazetest.Must(NewBook(a))
	au := BuildAuthorList(a)
	e := lazetest.Must(au.Append())
	e.SetGivenName(str(a, "x"))
	if err := laze.Validate(a, e.VALUE()); err != nil {
		t.Errorf("Validate: %v", err)
	}
	var text strings.Builder
	if err := lazejson.Marshal(&text, a, e.VALUE()); err != nil || text.String() != `{"givenName":"x","familyName":""}` {
		t.Errorf("Marshal: %s, %v", &text, err)
	}
	b.SetAuthor(lazetest.Must(au.Finish()))
	d := lazetest.Must(NewBook(a))
	_ = BuildAuthorList(a)
	if err := laze.Validate(a, d.VALUE()); err != nil {
		t.Errorf("book with a dropped empty builder: %v", err)
	}
}
