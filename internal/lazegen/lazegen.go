// Package lazegen is the commands of the laze tool without their argument parsing: a [TemplateSet]
// is compiled, and as a generator runs once for each package of a build. [Run] is laze gen.
package lazegen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/generator"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lib"
	"laze.build/laze/internal/program"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/internal/wasmlib"
	"laze.build/laze/lazehtml"
	"laze.build/laze/lazejson"
	"laze.build/laze/lazeschema"
)

// builtIn are the packages that every tool holds. A run writes no code for one, unless it is the
// run's input.
var builtIn = []*laze.Linked{&meta.Compiled, &layout.Compiled, &program.Compiled, &lazehtml.Compiled, &generator.Compiled}

func isBuiltIn(name string) bool {
	return slices.ContainsFunc(builtIn, func(l *laze.Linked) bool { return l.Package() == name })
}

// TemplateSet is a template set's texts: its package's document, package.json, and its sources.
type TemplateSet struct {
	Package lazeschema.Source
	Sources []lazeschema.Source
}

// ReadTemplateSet reads the set in dir: package.json, and each *.tmpl file, a source labelled with
// its name.
func ReadTemplateSet(dir string) (*TemplateSet, error) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	read := func(name string) (lazeschema.Source, error) {
		path := filepath.Join(dir, name)
		b, err := os.ReadFile(path)
		if err == nil && !utf8.Valid(b) {
			err = fmt.Errorf("%s: stream did not contain valid UTF-8", path)
		}
		return lazeschema.Source{Label: name, Text: string(b)}, err
	}
	set := &TemplateSet{}
	for _, e := range es {
		if filepath.Ext(e.Name()) != ".tmpl" {
			continue
		}
		s, err := read(e.Name())
		if err != nil {
			return nil, err
		}
		set.Sources = append(set.Sources, s)
	}
	if set.Package, err = read("package.json"); err != nil {
		return nil, err
	}
	return set, nil
}

// ReadDocuments reads the schema document in each of files.
func ReadDocuments(files []string) ([]lazeschema.Document, error) {
	docs := make([]lazeschema.Document, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		d, err := parse(f, b)
		if err != nil {
			return nil, err
		}
		docs = append(docs, d)
	}
	return docs, nil
}

// parse returns the document text, which an error names by label.
func parse(label string, text []byte) (lazeschema.Document, error) {
	d, err := lazeschema.Parse(text)
	if e := (*lazejson.Error)(nil); errors.As(err, &e) {
		err = fault(label, fmt.Sprintf("%s at \"#%s\"", e.Code, e.Pointer))
	}
	return d, err
}

// fault returns the error message of the text that label names.
func fault(label, message string) error {
	return &lazeschema.SetError{Diagnostics: []lazeschema.Diagnostic{{Label: label, Message: message}}}
}

// build builds root, which an error names by label, with uses and the document of laze:generator.
func build(label string, root lazeschema.Document, uses []lazeschema.Document) (*laze.Linked, error) {
	all := append(slices.Clone(uses), lazeschema.DocumentOf(&generator.Compiled))
	l, err := lazeschema.Build(root, all...)
	if e := (*lazeschema.Error)(nil); errors.As(err, &e) {
		if e.Code == "load" {
			e.Message = "no document of " + e.Message
		}
		err = fault(label, e.Error())
	}
	return l, err
}

// Compile compiles the set in mode, as lazeschema.CompileSet does. Its package is built with the
// documents uses.
func (s *TemplateSet) Compile(mode lazeschema.Mode, uses []lazeschema.Document) ([]byte, []lazeschema.Diagnostic, error) {
	pkg, err := s.build(uses)
	if err != nil {
		return nil, nil, err
	}
	return lazeschema.CompileSet(mode, pkg, s.Sources)
}

func (s *TemplateSet) build(uses []lazeschema.Document) (*laze.Linked, error) {
	doc, err := parse(s.Package.Label, []byte(s.Package.Text))
	if err != nil {
		return nil, err
	}
	return build(s.Package.Label, doc, uses)
}

// Input is what a generator runs over: the build of one package.
type Input struct {
	// Label names the document in errors, and Doc is the package's document.
	Label string
	Doc   []byte
	// Uses holds the document of each package the build or the set uses that is not built in.
	Uses []lazeschema.Document
	// Links gives, as name=location, where the code of a package is, which the run does not write.
	// A name without a version is each version that no other name is.
	Links [][2]string
	// Params gives, as name=value, each value of the set's interface params.
	Params [][2]string
}

// Generate runs the set, a generator, once for each package of the build of in, and returns the
// files it writes, those of in's package first. The built-in packages that it uses, and those that
// in.Links gives the place of, are not written. A .go file is formatted as gofmt formats it. An
// error in the set, the build or a run is a *lazeschema.SetError.
func (s *TemplateSet) Generate(in *Input) ([]File, error) {
	doc, err := parse(in.Label, in.Doc)
	if err != nil {
		return nil, err
	}
	uses := in.Uses
	if !isBuiltIn(doc.Package()) {
		uses = append(slices.Clone(uses), doc)
	}
	pkg, err := s.build(uses)
	if err != nil {
		return nil, err
	}
	file, _, err := lazeschema.CompileSet(lazeschema.Text, pkg, s.Sources)
	if e := (*lazeschema.SetError)(nil); errors.As(err, &e) {
		e.Diagnostics = e.Diagnostics[:1]
	}
	if err != nil {
		return nil, err
	}
	root, err := build(in.Label, doc, in.Uses)
	if err != nil {
		return nil, err
	}
	// The core reads the generator's packages from the same list as the ones it runs for.
	g, err := newRun(file, wasmlib.Closure(root, pkg), in)
	if err != nil {
		return nil, err
	}
	var out []File
	// The packages of root come first in the list.
	for i, l := range slices.Backward(g.packages[:len(wasmlib.Closure(root))]) {
		if l != root && (isBuiltIn(l.Package()) || linked(in.Links, l)) {
			continue
		}
		files, err := g.generate(uint32(i))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if slices.ContainsFunc(out, func(o File) bool { return o.Path == f.Path }) {
				return nil, errors.New("two packages have the file " + f.Path)
			}
			out = append(out, f)
		}
	}
	return out, nil
}

// linked reports whether links gives where the code of l is.
func linked(links [][2]string, l *laze.Linked) bool {
	full := l.Package()
	name, _, _ := strings.Cut(full, "@")
	return slices.ContainsFunc(links, func(p [2]string) bool { return p[0] == full || p[0] == name })
}

// run is the runs of a generator over a list of packages.
type run struct {
	core     *wasmlib.Lib
	packages []*laze.Linked
	arena    laze.Arena // holds in
	in       lib.TemplatesGenerateInput
	out      laze.Arena // the result of the last run
	work     *laze.Work
}

// newRun returns the runs of the generator whose .laze file is file. packages holds its packages and
// those it runs for, each after those it imports.
func newRun(file []byte, packages []*laze.Linked, in *Input) (*run, error) {
	g := &run{core: wasmlib.New(), packages: packages}
	set := laze.MakeArena(file, uint32(len(file)))
	g.in.Generator = program.Program{VIEW: laze.View{Arena: &set, Offset: laze.Reserved}}
	var err error
	if g.in.Schemas, err = wasmlib.Schemas(&g.arena, g.packages); err != nil {
		return nil, err
	}
	if g.in.Links, err = lib.NewLinkList(&g.arena, uint32(len(in.Links))); err != nil {
		return nil, err
	}
	for i, l := range in.Links {
		pkg, location, err := pair(&g.arena, l)
		if err != nil {
			return nil, err
		}
		x := g.in.Links.At(uint32(i))
		x.SetPackage(pkg)
		x.SetLocation(location)
	}
	if g.in.Params, err = lib.NewParamList(&g.arena, uint32(len(in.Params))); err != nil {
		return nil, err
	}
	for i, p := range in.Params {
		name, value, err := pair(&g.arena, p)
		if err != nil {
			return nil, err
		}
		x := g.in.Params.At(uint32(i))
		x.SetName(name)
		x.SetValue(value)
	}
	g.work = wasmlib.Work(uint32(len(file)) + g.arena.Len())
	return g, nil
}

// pair allocates the strings of p in a.
func pair(a *laze.Arena, p [2]string) (laze.String, laze.String, error) {
	x, err := a.NewString(p[0])
	if err != nil {
		return x, x, err
	}
	y, err := a.NewString(p[1])
	return x, y, err
}

// generate runs the generator for package i, and returns the files it writes: the package's .laze
// file, if its code reads it, and its code.
func (g *run) generate(i uint32) ([]File, error) {
	var code bytes.Buffer
	g.out.Reset()
	res, err := lib.NewTemplatesGenerateResult(&g.out)
	if err != nil {
		return nil, err
	}
	g.in.Target = i
	err = g.core.Templates.Generate(context.Background(), g.work, g.in, lib.TemplatesGenerateOutput{Code: &code, RESULT: res})
	if err != nil {
		return nil, err
	}
	if e, failed := res.Error(); failed {
		return nil, &lazeschema.SetError{Diagnostics: []lazeschema.Diagnostic{{Label: e.Label().String(), Line: e.Line(), Col: e.Col(), Message: e.Message().String()}}}
	}
	made, _ := res.Ok()
	var files []File
	if path, ok := made.Embed().Get(); ok {
		files = append(files, File{Path: path.String(), Data: g.packages[i].Schema.Arena.Bytes()})
	}
	f := File{Path: made.Path().String(), Data: code.Bytes()}
	if strings.HasSuffix(f.Path, ".go") {
		if f.Data, err = format.Source(f.Data); err != nil {
			return nil, PathError(f.Path, err)
		}
	}
	return append(files, f), nil
}

// Usage is the laze gen command's usage.
const Usage = "usage: laze gen -t <template dir> [-D name=value]... [-use file]... [-L name=location]... -o <dir> input.json"

// Run is the laze gen command, given its arguments after gen. It writes each file the set gives
// under -o, once all are given, and writes nothing if the run fails. -use gives the document of a
// package that the input or the set uses, -L where the code of a package is, which is not written,
// and -D a value of the set's interface params. Each flag but -use is given once per name.
func Run(args []string) error {
	var dir, out, input string
	in := &Input{}
	var uses []string
	add := func(v string, to *[][2]string) error {
		name, value, ok := strings.Cut(v, "=")
		for _, p := range *to {
			ok = ok && p[0] != name
		}
		if !ok {
			return errors.New(Usage)
		}
		*to = append(*to, [2]string{name, value})
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if input != "" {
				return errors.New(Usage)
			}
			input = a
			continue
		}
		if i++; i == len(args) {
			return errors.New(Usage)
		}
		v := args[i]
		var err error
		switch {
		case a == "-t" && dir == "":
			dir = v
		case a == "-o" && out == "":
			out = v
		case a == "-D":
			err = add(v, &in.Params)
		case a == "-L":
			err = add(v, &in.Links)
		case a == "-use":
			uses = append(uses, v)
		default:
			err = errors.New(Usage)
		}
		if err != nil {
			return err
		}
	}
	if dir == "" || out == "" || input == "" {
		return errors.New(Usage)
	}
	set, err := ReadTemplateSet(dir)
	if err != nil {
		return err
	}
	in.Label = input
	if in.Doc, err = os.ReadFile(input); err != nil {
		return err
	}
	if in.Uses, err = ReadDocuments(uses); err != nil {
		return err
	}
	files, err := set.Generate(in)
	if err != nil {
		return err
	}
	for i := range files {
		files[i].Path = filepath.Join(out, files[i].Path)
	}
	return WriteFiles(files...)
}

// File is a file to write.
type File struct {
	Path string
	Data []byte
}

// WriteFiles writes each file, making its directory if it has none. It writes all to temporary
// files, then renames each to its place. An error leaves no temporary file, and names its file.
func WriteFiles(files ...File) error {
	var written [][2]string
	var err error
	for _, f := range files {
		var tmp, dst string
		if tmp, dst, err = start(f.Path, f.Data); err != nil {
			break
		}
		written = append(written, [2]string{tmp, dst})
	}
	for i, w := range written {
		if err == nil {
			err = PathError(files[i].Path, os.Rename(w[0], w[1]))
		}
		if err != nil {
			os.Remove(w[0])
		}
	}
	return err
}

// PathError returns err, if it isn't nil, as an error of path, without the operation and paths it
// repeats.
func PathError(path string, err error) error {
	if err == nil {
		return nil
	}
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		err = pe.Err
	}
	if le := (*os.LinkError)(nil); errors.As(err, &le) {
		err = le.Err
	}
	return fmt.Errorf("%s: %w", path, err)
}

// start writes b to a temporary file beside path, making path's directory, and returns the
// temporary file and the file to rename it to, which is path, or the file path names if path is a
// symbolic link. The temporary file takes an existing file's permissions.
func start(path string, b []byte) (tmp, dst string, err error) {
	failed := func(err error) (string, string, error) {
		return "", "", PathError(path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return failed(err)
	}
	dst, perm := path, fs.FileMode(0o666)
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&fs.ModeSymlink != 0:
		if dst, err = filepath.EvalSymlinks(path); err != nil {
			return failed(err)
		}
		if info, err = os.Stat(dst); err != nil {
			return failed(err)
		}
		fallthrough
	case err == nil:
		perm = info.Mode().Perm()
	case !errors.Is(err, fs.ErrNotExist):
		return failed(err)
	}
	tmp = filepath.Join(filepath.Dir(dst), fmt.Sprintf(".%s.%d.tmp", filepath.Base(dst), os.Getpid()))
	err = os.WriteFile(tmp, b, perm)
	if err == nil && info != nil {
		err = os.Chmod(tmp, perm)
	}
	if err != nil {
		os.Remove(tmp)
		return failed(err)
	}
	return tmp, dst, nil
}
