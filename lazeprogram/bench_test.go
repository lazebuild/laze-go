package lazeprogram_test

import (
	"bytes"
	"context"
	"encoding/json"
	htmltemplate "html/template"
	"io"
	"strconv"
	"strings"
	"testing"
	texttemplate "text/template"

	"laze.build/laze"
	"laze.build/laze/internal/bookstore"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/linked/library"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeprogram"
	"laze.build/laze/lazeschema"
)

// These are the workloads of laze's crates/laze/benches/rules.rs, with two more: arith1000, whose rule
// computes with each element, and each1000, whose elements each have a rule.

// workloadTypes is the types of the same file, less its book, which is bookstore's here, with the types
// of the workloads added here.
const workloadTypes = `{"$schema":"laze:schema","$package":"bench:rules",
	"user":{"$type":"record",
		"name":{"$type":"string","$rules":[
			{"id":"string.min_len","expression":"size(this) >= 1"},
			{"id":"string.max_len","message":"at most 5 characters","expression":"size(this) <= 5"}]},
		"password":"string",
		"confirmPassword":"string",
		"$rules":[{"id":"password.confirmation","message":"password and confirmation must match",
			"expression":"this.password == this.confirmPassword"}]},
	"getBookRequest":{"$type":"record",
		"path":{"$type":"string","$rules":[{"id":"path.pattern",
			"expression":"this.startsWith('publishers/') && this.contains('/books/')"}]}},
	"email":{"$type":"string",
		"$rules":[{"id":"email","expression":"this.matches('^[a-z0-9.]+@[a-z0-9-]+(\\\\.[a-z0-9-]+)+$')"}]},
	"scores":{"$type":"list","of":"s64","$rules":[{"id":"scores.all","expression":"this.all(x, x >= 0)"}]},
	"doubled":{"$type":"list","of":"s64","$rules":[{"id":"doubled.all","expression":"this.all(x, x * 2 + 1 - x >= 0)"}]},
	"small":{"$type":"list","of":{"$type":"s64","$rules":[{"id":"small.max","expression":"this < 1000"}]}},
	"ids":{"$type":"list","of":"s64","$rules":[{"id":"ids.in","expression":"999 in this"}]}
}`

type workload struct {
	name       string
	v          laze.Value
	violations int
}

// repeat is item n times, comma-separated, with {i} replaced by the index.
func repeat(n int, item string) string {
	xs := make([]string, n)
	for i := range xs {
		xs[i] = strings.ReplaceAll(item, "{i}", strconv.Itoa(i))
	}
	return strings.Join(xs, ",")
}

// build builds the package of doc, which uses only built-in packages.
func build(tb testing.TB, doc string) *laze.Linked {
	l, err := lazetest.Build(doc, lazetest.NoDocuments)
	if err != nil {
		tb.Fatal(err)
	}
	return l
}

// decode decodes the JSON in as a value of t, in an arena of its own.
func decode(tb testing.TB, t laze.Type, in string) laze.Value {
	v, err := new(lazejson.Codec).Unmarshal(t, []byte(in), new(laze.Arena))
	if err != nil {
		tb.Fatal(err)
	}
	return v
}

// workloads returns the workloads, each a value and how many violations a check of it finds.
func workloads(tb testing.TB) []workload {
	l := build(tb, workloadTypes)
	ty := func(name string) laze.Type {
		t, ok := l.Lookup(name)
		if !ok {
			tb.Fatalf("no type %q", name)
		}
		return t
	}
	a := new(laze.Arena)
	bk := lazetest.Must(bookstore.NewBook(a))
	bk.SetPrice(-1)
	isbn := lazetest.Must(bookstore.NewStringList(a, 100))
	for i := range isbn.Len() {
		isbn.Set(i, lazetest.Must(a.NewString("978")))
	}
	bk.SetIsbn(isbn)
	au := lazetest.Must(bookstore.NewAuthorList(a, 100))
	for _, x := range au.All() {
		x.SetGivenName(lazetest.Must(a.NewString("Terry")))
	}
	bk.SetAuthor(au)
	return []workload{
		{"book", bk.VALUE(), 1},
		{"user", decode(tb, ty("user"), `{"name":"","password":"x","confirmPassword":""}`), 2},
		{"shelf", decode(tb, library.TypeShelf, `{"name":"fiction","books":[`+
			repeat(100, `{"title":"Dune {i}","tags":["sf","classic"],"format":"paper"}`)+
			`],"byIsbn":{"9780441013593":{"title":"Dune","tags":[],"format":"ebook"}},"short":"sf"}`), 0},
		{"startsWith", decode(tb, ty("getBookRequest"), `{"path":"publishers/penguin/books/dune"}`), 0},
		{"matches", decode(tb, ty("email"), `"ada.lovelace@analytical-engine.example.org"`), 0},
		{"all1000", decode(tb, ty("scores"), "["+repeat(1000, "{i}")+"]"), 0},
		{"arith1000", decode(tb, ty("doubled"), "["+repeat(1000, "{i}")+"]"), 0},
		{"each1000", decode(tb, ty("small"), "["+repeat(1000, "{i}")+"]"), 0},
		{"in1000", decode(tb, ty("ids"), "["+repeat(1000, "{i}")+"]"), 0},
	}
}

// violations checks v in work and counts its violations.
func violations(r *lazeprogram.Rules, work *laze.Work, v laze.Value) (int, error) {
	n := 0
	for _, err := range r.Check(work, v) {
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// BenchmarkCheck checks each workload's value, validating it first, in one Work.
func BenchmarkCheck(b *testing.B) {
	for _, w := range workloads(b) {
		b.Run(w.name, func(b *testing.B) {
			r, err := lazeprogram.NewRules(w.v.Type)
			if err != nil {
				b.Fatal(err)
			}
			work := laze.Work{Memory: make([]byte, 1<<20)}
			b.ReportAllocs()
			for b.Loop() {
				if n, err := violations(r, &work, w.v); err != nil || n != w.violations {
					b.Fatal(n, err)
				}
			}
		})
	}
}

// This is the 300-hole page of laze-es's bench/html.ts: 100 items, each a URL component, an
// attribute and element content.

const listTypes = `"item": {"$type": "record", "name": "string", "qty": "u32"},
	"order": {"$type": "record", "id": "string", "items": {"$type": "list", "of": "item"}}`

const listPage = `<!DOCTYPE html>
<ul>
{% for x in site.order.items %}<li><a href="/items/{{ x.name }}" title="{{ x.name }}">{{ x.name }}</a></li>
{% end %}</ul>
`

const listGo = `<!DOCTYPE html>
<ul>
{{range .Items}}<li><a href="/items/{{.Name}}" title="{{.Name}}">{{.Name}}</a></li>
{{end}}</ul>
`

type item struct {
	Name string `json:"name"`
	Qty  uint32 `json:"qty"`
}

type order struct {
	ID    string `json:"id"`
	Items []item `json:"items"`
}

func listOrder() order {
	o := order{ID: "o-1"}
	for i := range 100 {
		o.Items = append(o.Items, item{Name: `pen & "ink" <` + strconv.Itoa(i) + `>`, Qty: uint32(i)})
	}
	return o
}

// This is the page with mixed contexts: lang and class attributes, title, a stylesheet's resource
// URL component, a JSON script, and for each of 50 users a conditional attribute, a link's URL
// start through the scheme filter, element content, an image's URL component and an alt attribute.

const mixedTypes = `"user": {"$type": "record", "id": "s64", "name": "string", "role": "string", "site": "string", "admin": "bool"},
	"boot": {"$type": "record", "user": "string", "n": "s64"},
	"page": {"$type": "record", "lang": "string", "title": "string", "css": "string", "boot": "boot",
		"users": {"$type": "list", "of": "user"}}`

const mixedPage = `<!DOCTYPE html>
<html lang="{{ site.page.lang }}">
<head>
<title>{{ site.page.title }}</title>
<link rel="stylesheet" href="/static/{{ site.page.css }}">
<script type="application/json" id="boot">{{ site.page.boot }}</script>
</head>
<body>
{% for u in site.page.users %}<div class="user {{ u.role }}" {% if u.admin %}data-admin {% end %}>
<a href="{{ u.site }}">{{ u.name }}</a> <img src="/avatars/{{ u.id }}.png" alt="{{ u.name }}">
</div>
{% end %}</body>
</html>
`

const mixedGo = `<!DOCTYPE html>
<html lang="{{.Lang}}">
<head>
<title>{{.Title}}</title>
<link rel="stylesheet" href="/static/{{.CSS}}">
<script type="application/json" id="boot">{{.Boot}}</script>
</head>
<body>
{{range .Users}}<div class="user {{.Role}}" {{if .Admin}}data-admin {{end}}>
<a href="{{.Site}}">{{.Name}}</a> <img src="/avatars/{{.ID}}.png" alt="{{.Name}}">
</div>
{{end}}</body>
</html>
`

type user struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	Site  string `json:"site"`
	Admin bool   `json:"admin"`
}

type boot struct {
	User string `json:"user"`
	N    int64  `json:"n"`
}

type page struct {
	Lang  string `json:"lang"`
	Title string `json:"title"`
	CSS   string `json:"css"`
	Boot  boot   `json:"boot"`
	Users []user `json:"users"`
}

func mixedData() page {
	p := page{Lang: "en", Title: `Users </title><script>alert(1)</script>`, CSS: "app.css", Boot: boot{User: "</script><script>", N: 50}}
	sites := []string{"https://example.com/a?b=c&d", "JaVaScRiPt:alert(1)", "/local/path", "mailto:x@example.com"}
	for i := range 50 {
		p.Users = append(p.Users, user{
			ID:    int64(i),
			Name:  `Ann "<b>" & co ` + strconv.Itoa(i),
			Role:  `x" onclick="alert(1)`,
			Site:  sites[i%len(sites)],
			Admin: i%3 == 0,
		})
	}
	return p
}

// loadPage compiles body in mode as the define main of an export, over types,
// and instantiates it with host code whose one value member, site.name, of type name, is data.
func loadPage(tb testing.TB, mode lazeschema.Mode, types, body, name string, data any) *lazeprogram.Export {
	sinks := `"out": {"$type": "sink", "of": "u8"}`
	if mode == lazeschema.HTML {
		sinks = `"out": {"$type": "sink", "of": "html.html"}, "reports": {"$type": "sink", "of": "html.report"}`
	}
	doc := `{"$schema": "laze:schema", "$package": "bench:page", "$use": {"html": "laze:html"}, ` + types + `,
		"site": {"$type": "interface", "` + name + `": "` + name + `"},
		"pages": {"$type": "interface", "main": {"$type": "func", "params": {` + sinks + `}}},
		"web": {"$type": "world", "imports": ["site"], "exports": ["pages"]}}`
	l := build(tb, doc)
	file, _, err := lazeschema.CompileSet(mode, l, []lazeschema.Source{{Label: "main.tmpl", Text: "{% define main %}" + body + "{% end %}"}})
	if err != nil {
		tb.Fatal(err)
	}
	set, err := lazeprogram.LoadSet(file, l)
	if err != nil {
		tb.Fatal(err)
	}
	v, err := json.Marshal(data)
	if err != nil {
		tb.Fatal(err)
	}
	site, _ := l.Interface("site")
	in, err := lazeprogram.Instantiate(context.Background(), &laze.Work{Memory: make([]byte, 1<<20)}, set, &host{site, map[string]json.RawMessage{"site." + name: v}})
	if err != nil {
		tb.Fatal(err)
	}
	e, _ := in.Export("pages")
	return e
}

// pageRender is a render of a page: its export and its arguments.
type pageRender struct {
	e    *lazeprogram.Export
	args []laze.Arg
}

// newRender returns a render of the func main of e to out.
func newRender(e *lazeprogram.Export, out io.Writer) *pageRender {
	return &pageRender{e, sinks(e.Interface(), 0, 0, out, func(laze.View) error { return nil })}
}

func (r *pageRender) render(work *laze.Work) error {
	return laze.Call(context.Background(), r.e, work, 0, r.args, laze.View{})
}

func TestBenchPages(t *testing.T) {
	// The pages render the same bytes in laze's HTML mode and html/template apart from two
	// differences of escaping: in a URL component html/template writes & as &amp;, laze as %26, and
	// a filtered URL is #ZgotmplZ in html/template, about:invalid#laze in laze.
	for _, c := range []struct {
		laze *lazeprogram.Export
		goT  *htmltemplate.Template
		data any
		norm *strings.Replacer
	}{
		{loadPage(t, lazeschema.HTML, listTypes, listPage, "order", listOrder()), htmltemplate.Must(htmltemplate.New("").Parse(listGo)), listOrder(),
			strings.NewReplacer("%20&amp;%20", "%20%26%20")},
		{loadPage(t, lazeschema.HTML, mixedTypes, mixedPage, "page", mixedData()), htmltemplate.Must(htmltemplate.New("").Parse(mixedGo)), mixedData(),
			strings.NewReplacer("%20&amp;%20", "%20%26%20", "#ZgotmplZ", "about:invalid#laze")},
	} {
		var l bytes.Buffer
		if err := newRender(c.laze, &l).render(&laze.Work{Memory: make([]byte, 1<<20)}); err != nil {
			t.Fatal(err)
		}
		var g bytes.Buffer
		if err := c.goT.Execute(&g, c.data); err != nil {
			t.Fatal(err)
		}
		if got, want := l.String(), c.norm.Replace(g.String()); got != want {
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			t.Errorf("at byte %d, laze %q, html/template %q", i, got[max(i-40, 0):min(i+80, len(got))], want[max(i-40, 0):min(i+80, len(want))])
		}
	}
}

// bench benchmarks f, alone and as name/parallel from GOMAXPROCS goroutines, each with a
// Work of its own.
func bench(b *testing.B, name string, f func(work *laze.Work) error) {
	b.Run(name, func(b *testing.B) {
		work := laze.Work{Memory: make([]byte, 1<<20)}
		b.ReportAllocs()
		for b.Loop() {
			if err := f(&work); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run(name+"/parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			work := laze.Work{Memory: make([]byte, 1<<20)}
			for pb.Next() {
				if err := f(&work); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}

// BenchmarkPage renders the 300-hole page from an instance value, and with html/template and
// text/template from the Go struct.
func BenchmarkPage(b *testing.B) {
	o := listOrder()
	for _, c := range []struct {
		name string
		e    *lazeprogram.Export
	}{
		{"native-html-view", loadPage(b, lazeschema.HTML, listTypes, listPage, "order", o)},
		{"native-text-view", loadPage(b, lazeschema.Text, listTypes, listPage, "order", o)},
	} {
		bench(b, c.name, newRender(c.e, io.Discard).render)
	}
	ht := htmltemplate.Must(htmltemplate.New("").Parse(listGo))
	bench(b, "html-template", func(*laze.Work) error { return ht.Execute(io.Discard, o) })
	tt := texttemplate.Must(texttemplate.New("").Parse(listGo))
	b.Run("text-template", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := tt.Execute(io.Discard, o); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkMixedPage renders the page with mixed contexts, and with html/template.
func BenchmarkMixedPage(b *testing.B) {
	d := mixedData()
	e := loadPage(b, lazeschema.HTML, mixedTypes, mixedPage, "page", d)
	b.Run("native-html-view", func(b *testing.B) {
		work := laze.Work{Memory: make([]byte, 1<<20)}
		r := newRender(e, io.Discard)
		b.ReportAllocs()
		for b.Loop() {
			if err := r.render(&work); err != nil {
				b.Fatal(err)
			}
		}
	})
	ht := htmltemplate.Must(htmltemplate.New("").Parse(mixedGo))
	b.Run("html-template", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := ht.Execute(io.Discard, d); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkHostCall renders 1000 calls of a host func that gives back its argument.
func BenchmarkHostCall(b *testing.B) {
	for _, c := range []struct{ name, ty, arg string }{
		{"scalar", "s64", "1"},
		{"text", "string", "'hello'"},
	} {
		decls := `"h":{"$type":"interface","f":{"$type":"func","params":{"x":"` + c.ty + `"},"result":"` + c.ty + `"}}`
		e, err := exportMain(b, decls, strings.Repeat("{{ h.f("+c.arg+") }}", 1000), func(_ *laze.Work, _ uint32, args []laze.Arg, out laze.View) error {
			if args[0].Kind == laze.ArgScalar {
				out.PutU64(0, args[0].Bits)
				return nil
			}
			return putText(out, string(args[0].Bytes))
		})
		if err != nil {
			b.Fatal(err)
		}
		args := []laze.Arg{{Kind: laze.ArgSink, Sink: laze.MakeSink(io.Discard)}}
		bench(b, c.name, func(work *laze.Work) error {
			return laze.Call(b.Context(), e, work, 0, args, laze.View{})
		})
	}
}

// BenchmarkLoad loads the rules of a type.
func BenchmarkLoad(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := lazeprogram.NewRules(library.TypeShelf); err != nil {
			b.Fatal(err)
		}
	}
}
