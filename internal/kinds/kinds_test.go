package kinds

import (
	"slices"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
)

// note is what the loop of violations adds to the arena for each. No rule may read it as the value that it checks.
const note = "\x07\x07\x07\x07\x07\x07\x07\x07\x07"

// violations returns the path and the rule of each violation of v, whose check works in a.
func violations[T laze.Typed](rules *lazeprogram.Rules, a *laze.Arena, v T) []string {
	var got []string
	for x, err := range rules.Check(a, v) {
		lazetest.Check(err)
		got = append(got, x.Path()+" "+x.Rule.String())
		lazetest.Must(a.NewString(note))
	}
	return got
}

// check reads text as a T, checks it with the rules of ty, which it breaks as want says, and writes it.
func check[T laze.Generated[T]](t *testing.T, ty laze.Type, text string, want ...string) {
	t.Helper()
	a, work := lazetest.Arena(), lazetest.Arena()
	rules := lazetest.Must(lazeprogram.NewRules(ty))
	v, err := lazejson.Unmarshal[T](a, strings.NewReader(text))
	if err != nil {
		t.Fatalf("%T: %s: %v", v, text, err)
	}
	if err := laze.Validate(work, v); err != nil {
		t.Errorf("%T: %s: %v", v, text, err)
	}
	for _, in := range []*laze.Arena{work, a} {
		n := in.Len()
		if got := violations(rules, in, v); !slices.Equal(got, want) {
			t.Errorf("%T: %s breaks %q, want %q", v, text, got, want)
		}
		if got := violations(rules, in, laze.Value{Type: ty, Arg: v.VALUE().Arg}); !slices.Equal(got, want) {
			t.Errorf("%s as a Value breaks %q, want %q", text, got, want)
		}
		if added := int(in.Len() - n); added != 2*len(want)*len(note) {
			t.Errorf("%T: the checks and their loops add %d bytes", v, added)
		}
	}
	var out strings.Builder
	if err := lazejson.Marshal(&out, work, v); err != nil || out.String() != text {
		t.Errorf("%T: %s, %v, want %s", v, &out, err, text)
	}
	r := strings.NewReader(text)
	if n := testing.AllocsPerRun(10, func() {
		a.Reset()
		r.Reset(text)
		v := lazetest.Must(lazejson.Unmarshal[T](a, r))
		for range rules.Check(work, v) {
		}
		out.Reset()
		out.Grow(len(text))
		lazetest.Check(lazejson.Marshal(&out, work, v))
	}); n > 1 {
		t.Errorf("%T: %v allocations beside that of the text", v, n-1)
	}
}

func TestEveryKind(t *testing.T) {
	check[Item](t, TypeItem, `{"n":0}`, "/n n.some")
	check[Pair](t, TypePair, `["a",{"n":0}]`, "/1/n n.some")
	check[Choice](t, TypeChoice, `{"some":{"n":0}}`, "/some/n n.some")
	check[Outcome](t, TypeOutcome, `{"ok":{"n":0}}`, "/ok/n n.some")
	check[Maybe](t, TypeMaybe, `{"n":0}`, "/n n.some")
	check[Maybe](t, TypeMaybe, `null`)
	check[Dims](t, TypeDims, `[{"n":1},{"n":0}]`, "/1/n n.some")
	check[Tags](t, TypeTags, `["a","bcde","f","ghij"]`, "/1 tag.short", "/3 tag.short")
	check[Tags](t, TypeTags, `[]`)
	check[FewTags](t, TypeFewTags, `["a","bcde"]`, " tags.few", "/1 tag.short")
	check[Blob](t, TypeBlob, `"aGk="`)
	check[Headers](t, TypeHeaders, `{"b":"c","a/b":"bcde"}`, "/a~1b tag.short")
	check[Ages](t, TypeAges, `{"ann":{"n":3},"bob":{"n":0}}`, "/bob/n n.some")
	check[Ages](t, TypeAges, `{}`, " ages.some")
	check[Cover](t, TypeCover, `{"n":0}`, "/n n.some")
	check[Cover](t, TypeCover, `{"n":10}`, " cover.small")
	check[Crate](t, TypeCrate, `["a","bcde"]`, "/1 tag.short")
	check[Status](t, TypeStatus, `"off"`, " status.on")
	check[Status](t, TypeStatus, `"on"`)
	check[Perms](t, TypePerms, `["write"]`, " perms.read")
	check[Perms](t, TypePerms, `[]`, " perms.read", " perms.some", " perms.write")
}

// The reads of a value are values too, whatever their kind.
func TestFields(t *testing.T) {
	a := lazetest.Arena()
	bag := lazetest.Must(lazejson.Unmarshal[Bag](a, strings.NewReader(
		`{"tags":["a"],"ages":{"b":{"n":1}},"cover":{"n":2},"status":"off","perms":["read"],"names":["c"]}`)))
	for want, v := range map[string]laze.Value{
		`["a"]`:         bag.Tags().VALUE(),
		`{"b":{"n":1}}`: bag.Ages().VALUE(),
		`{"n":2}`:       bag.Cover().VALUE(),
		`"off"`:         bag.Status().VALUE(),
		`["read"]`:      bag.Perms().VALUE(),
		`["c"]`:         bag.Names().VALUE(),
		`"a"`:           {Type: TypeTag, Arg: bag.Tags().At(0).Arg()},
		`[]`:            Tags{}.VALUE(),
	} {
		if got, err := lazetest.JSON(v); err != nil || got != want {
			t.Errorf("%s, %v, want %s", got, err, want)
		}
	}
}

// copies copies text as a T to one that make returns, in the same arena, before a string that stays as it is.
func copies[T interface {
	~struct{ VIEW laze.View }
	laze.Generated[T]
}](t *testing.T, make func(*laze.Arena) (T, error), text string) {
	t.Helper()
	a := lazetest.Arena()
	v := lazetest.Must(lazejson.Unmarshal[T](a, strings.NewReader(text)))
	dst := lazetest.Must(make(a))
	next := lazetest.Must(a.NewString("next"))
	lazetest.Check(laze.CopyAt(dst, v))
	if got, err := lazetest.JSON(dst.VALUE()); err != nil || got != text || next.String() != "next" {
		t.Errorf("%T: the copy is %s, %v, before %q, want %s", v, got, err, next, text)
	}
}

func TestCopyAt(t *testing.T) {
	copies(t, NewItem, `{"n":7}`)
	copies(t, NewMaybe, `{"n":7}`)
	copies(t, NewDims, `[{"n":7},{"n":8}]`)
	copies(t, NewCover, `{"n":7}`)
	copies(t, NewCrate, `["a","b"]`)
	copies(t, NewDigit, `7`)
}

func TestValidate(t *testing.T) {
	a := lazetest.Arena()
	if err := laze.Validate(a, StatusOff); err != nil {
		t.Error(err)
	}
	if err := laze.Validate(a, Status(2)); err == nil || err.Error() != "bad_discriminant at offset 0" {
		t.Errorf("a status of no case: %v", err)
	}
	if err := laze.Validate(a, Perms(8)); err == nil || err.Error() != "bad_flags at offset 0" {
		t.Errorf("perms of no flag: %v", err)
	}
	if size, span, err := TypeTags.Measure(a, Tags{}.L.Arg()); size != 0 || span != 0 || err != nil {
		t.Errorf("no tags measure %d, %d, %v", size, span, err)
	}
	lazetest.MustPanic(t, "a view of no arena", func() { laze.Validate(a, Item{}) })
}

func TestValuesFunc(t *testing.T) {
	tags := lazetest.Must(lazejson.Unmarshal[Tags](lazetest.Arena(), strings.NewReader(`["a","b"]`)))
	var got []string
	lazetest.Check(laze.ValuesFunc(func(x Tags) error { got = append(got, x.At(1).String()); return nil }).Put(tags.L.Arg()))
	lazetest.Check(laze.ValuesFunc(func(x Status) error { got = append(got, x.String()); return nil }).Put(StatusOff.VALUE().Arg))
	lazetest.Check(laze.ValuesFunc(func(x laze.String) error { got = append(got, x.String()); return nil }).Put(tags.At(0).Arg()))
	if !slices.Equal(got, []string{"b", "off", "a"}) {
		t.Errorf("the funcs take %q", got)
	}
}
