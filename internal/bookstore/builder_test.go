package bookstore

import (
	"bytes"
	"errors"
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
	decoded, err := new(lazejson.Codec).Unmarshal(TypeRack, []byte(rackText), new(laze.Arena))
	if err != nil {
		t.Fatal(err)
	}
	want := lazetest.Must(laze.Copy(new(laze.Arena), decoded)).View.Arena.Bytes()
	for name, s := range map[string]Rack{
		"built":       builtRack(new(laze.Arena)),
		"set":         setRack(new(laze.Arena)),
		"small arena": builtRack(func() *laze.Arena { a := laze.MakeArena(make([]byte, 0, 16), laze.MaxSize); return &a }()),
	} {
		if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, s.VALUE()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := lazetest.Must(laze.Copy(new(laze.Arena), s.VALUE())).View.Arena.Bytes(); !bytes.Equal(got, want) {
			t.Errorf("%s: copy differs from decoding", name)
		}
		if out, err := new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, s.VALUE()); err != nil || string(out) != rackText {
			t.Errorf("%s: marshals as %s, %v", name, out, err)
		}
	}
}

// TestBuildPastMaxSize builds and copies a shelf in arenas too small for it. An allocation fails
// with ErrTooLarge, and once the arena is large enough the shelf is whole.
func TestBuildPastMaxSize(t *testing.T) {
	want := builtRack(new(laze.Arena)).VALUE()
	size := int(want.View.Arena.Len())
	for name, build := range map[string]func(*laze.Arena) laze.Value{
		"built": func(a *laze.Arena) laze.Value { return builtRack(a).VALUE() },
		"set":   func(a *laze.Arena) laze.Value { return setRack(a).VALUE() },
		"copy":  func(a *laze.Arena) laze.Value { return lazetest.Must(laze.Copy(a, want)) },
	} {
		whole := false
		for n := laze.Reserved; n <= 2*size; n++ {
			a := laze.MakeArena(nil, uint32(n))
			var v laze.Value
			if err := lazetest.Caught(func() { v = build(&a) }); err != nil {
				if err != laze.ErrTooLarge || whole || n >= 2*size {
					t.Fatalf("%s: max %d: %v", name, n, err)
				}
				continue
			}
			whole = true
			if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, v); err != nil || n < size {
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
	a := laze.MakeArena(nil, 1<<12)
	b := lazetest.Must(NewBook(&a))
	au := BuildAuthorList(&a)
	lazetest.Must(au.Append()).SetGivenName(str(&a, "A"))
	in := []byte(`{"path":"p","isbn":["x"],"price":1,"published":false,"edition":0,"author":[{"givenName":"g","familyName":"f"}]}`)
	v, err := new(lazejson.Codec).Unmarshal(TypeBook, in, &a)
	if err != nil {
		t.Fatal(err)
	}
	big := []byte(`{"path":"` + string(bytes.Repeat([]byte("x"), 1<<12)) + `"}`)
	var je *lazejson.Error
	if _, err := new(lazejson.Codec).Unmarshal(TypeBook, big, &a); !errors.As(err, &je) || je.Code != "too_large" {
		t.Fatalf("big: %v", err)
	}
	lazetest.Must(au.Append()).SetFamilyName(str(&a, "B"))
	b.SetAuthor(lazetest.Must(au.Finish()))
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, b.VALUE()); err != nil {
		t.Fatal(err)
	}
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, v); err != nil {
		t.Fatal(err)
	}
	if got := authors(b); len(got) != 2 || got[0] != "A " || got[1] != " B" {
		t.Errorf("authors %q", got)
	}
}

// TestStagedValue checks a staged element's VALUE before Finish, and a book allocated while a
// builder that staged nothing was dropped.
func TestStagedValue(t *testing.T) {
	a := new(laze.Arena)
	b := lazetest.Must(NewBook(a))
	au := BuildAuthorList(a)
	e := lazetest.Must(au.Append())
	e.SetGivenName(str(a, "x"))
	var ve *laze.ValidateError
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, e.VALUE()); !errors.As(err, &ve) || ve.Code != "out_of_bounds" {
		t.Errorf("Validate: %v", err)
	}
	if panicked(func() { laze.Copy(new(laze.Arena), e.VALUE()) }) == nil {
		t.Error("Copy didn't panic")
	}
	if panicked(func() {
		_, _ = new(lazejson.Codec).MarshalAppend(nil, &laze.Work{Memory: make([]byte, 1<<20)}, e.VALUE())
	}) == nil {
		t.Error("Marshal didn't panic")
	}
	b.SetAuthor(lazetest.Must(au.Finish()))
	d := lazetest.Must(NewBook(a))
	_ = BuildAuthorList(a)
	if _, err := laze.Validate(&laze.Work{Memory: make([]byte, 1<<20)}, d.VALUE()); err != nil {
		t.Errorf("book with a dropped empty builder: %v", err)
	}
}

func panicked(f func()) (p any) {
	defer func() { p = recover() }()
	f()
	return nil
}
