package lazeprogram_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/program"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// One load serves the rules of any type and any number of sets, of any package, by however many names. The package
// example:r imports two packages, which both import a third and name its types again.
func TestPackagesAreShared(t *testing.T) {
	again := `"$use":{"c":"example:c"},"m":{"$type":"c.n"},"ms":{"$type":"c.ns"},"hue":{"$type":"c.color"}}`
	docs := map[string]string{
		"example:a": `{"$schema":"laze:schema","$package":"example:a",` + again,
		"example:b": `{"$schema":"laze:schema","$package":"example:b",` + again,
		"example:c": `{"$schema":"laze:schema","$package":"example:c","color":{"$type":"enum","cases":["red","green"]},
			"n":{"$type":"u32","$rules":[{"id":"small","expression":"this < 3u"}]},"ns":{"$type":"list","of":"n"}}`,
	}
	l, err := lazetest.Build(`{"$schema":"laze:schema","$package":"example:r","$use":{"a":"example:a","b":"example:b"},
		"few":{"$type":"a.m","$rules":[{"id":"few","expression":"this < 2u"}]},
		"none":{"$type":"few","$rules":[{"id":"none","expression":"this < 1u"}]},
		"one":{"$type":"variant","m":"b.m"},
		"r":{"$type":"record","x":"none","y":"one","xs":"a.ms","hue":"b.hue","$rules":[
			{"id":"green","expression":"this.hue == 'green'"},{"id":"all","expression":"this.xs.all(x, x < 2u)"}]},
		"i":{"$type":"interface","f":{"$type":"func","params":{"r":"r","out":{"$type":"sink","of":"u8"}}}},
		"j":{"$type":"interface","g":{"$type":"func","params":{"r":"r","out":{"$type":"sink","of":"u8"}}}},
		"w":{"$type":"world","exports":["i","j"]}}`,
		func(name string) ([]byte, error) { return []byte(docs[name]), nil })
	if err != nil {
		t.Fatal(err)
	}
	packages := lazetest.Must(lazeprogram.Load(l, l.Imports[0], l))
	r, _ := l.Lookup("r")
	few, _ := l.Lookup("few")
	n, _ := l.Imports[0].Imports[0].Lookup("n")
	for _, c := range []struct {
		t           laze.Type
		value, want string
	}{
		{r, `{"x":0,"y":{"m":2},"xs":[0,1],"hue":"green"}`, ""},
		{r, `{"x":3,"y":{"m":3},"xs":[0,4],"hue":"red"}`, " green all small/x few/x none/x small/y/m small/xs/1"},
		{few, "2", " few"},
		{n, "3", " small"},
	} {
		a, got := lazetest.Arena(), ""
		for v, err := range packages.Rules(c.t).Check(a, lazetest.Must(lazejson.Decode(a, c.t, strings.NewReader(c.value)))) {
			if err != nil {
				t.Fatal(err)
			}
			got += " " + v.Rule.String() + v.Path()
		}
		if got != c.want {
			t.Errorf("%s breaks%s, want%s", c.value, got, c.want)
		}
	}
	value := lazetest.Must(lazejson.Decode(lazetest.Arena(), r, strings.NewReader(`{"x":0,"y":{"m":2},"xs":[0,1],"hue":"green"}`)))
	for source, want := range map[string]string{
		"{% define f %}{{ r.hue }}{% end %}{% define g %}{{ r.x }}{% end %}":             "green, 0",
		"{% define f %}{{ r.xs[1] + r.y.m }}{% end %}{% define g %}{{ r.hue }}{% end %}": "3, green",
	} {
		file, _, err := lazeschema.CompileSet(lazeschema.Text, l, []lazeschema.Source{{Label: "s.tmpl", Text: source}})
		if err != nil {
			t.Fatal(err)
		}
		in := lazetest.Must(lazeprogram.Instantiate(t.Context(), new(laze.Arena), lazetest.Must(packages.LoadSet(file))))
		i, _ := in.Export("i")
		j, _ := in.Export("j")
		var out strings.Builder
		err = render(i, lazetest.Arena(), value.Arg, laze.Arg{Stream: &out})
		out.WriteString(", ")
		if err = errors.Join(err, render(j, lazetest.Arena(), value.Arg, laze.Arg{Stream: &out})); err != nil || out.String() != want {
			t.Errorf("%s: %q, want %q, %v", source, &out, want, err)
		}
	}
}

// A package is loaded once, however many paths of imports lead to it. Load does not change the slice it is given.
func TestLoadOnce(t *testing.T) {
	top := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:p"}`, lazetest.NoDocuments))
	for i := range 64 {
		next := *top
		next.Hash, next.Imports = strconv.Itoa(i), []*laze.Linked{top, top}
		top = &next
	}
	given := []*laze.Linked{top, nil, nil}
	if _, err := lazeprogram.Load(given[:1]...); err != nil || given[1] != nil {
		t.Errorf("%v, and the slice has another package: %v", err, given[1] != nil)
	}
}

// A program is refused if it is of another version or names a package that is not loaded.
func TestLoadRefuses(t *testing.T) {
	for want, fill := range map[string]func(a *laze.Arena, p program.Program){
		"is of version 2": func(_ *laze.Arena, p program.Program) { p.SetVersion(2) },
		"names the package nowhere, which is not loaded": func(a *laze.Arena, p program.Program) {
			links := lazetest.Must(program.NewStringList(a, 1))
			links.Set(0, lazetest.Must(a.NewString("nowhere")))
			p.SetLinks(links)
		},
	} {
		file := lazetest.Arena()
		p := lazetest.Must(program.NewProgram(file))
		p.SetVersion(lazeprogram.Version)
		fill(file, p)
		l := *lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:p"}`, lazetest.NoDocuments))
		l.Program = p.VIEW
		if _, err := lazeprogram.Load(&l); err == nil || !strings.Contains(err.Error(), "the program of example:p "+want) {
			t.Errorf("%v, want %s", err, want)
		}
		_, err := lazetest.Must(lazeprogram.Load()).LoadSet(append([]byte(laze.ProgramHeader), file.Bytes()[laze.Reserved:]...))
		if err == nil || !strings.Contains(err.Error(), "the program of the set "+want) {
			t.Errorf("%v, want %s", err, want)
		}
	}
}
