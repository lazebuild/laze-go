package lazeschema

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strings"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lib"
	"laze.build/laze/internal/program"
	meta "laze.build/laze/internal/schema"
	"laze.build/laze/internal/wasmlib"
	"laze.build/laze/lazehtml"
	"laze.build/laze/lazejson"
)

// A Document is the schema document of a package. Goroutines may share one.
type Document struct {
	schema meta.Schema
	// linked is the package, if it is compiled already.
	linked *laze.Linked
}

// Parse returns the document whose JSON is text. A failure is a *lazejson.Error. A document nests at
// most 63 levels deep, one fewer than other values, as it is part of its package's .laze file. Parse
// finds only what decoding does, and Build checks the rest.
func Parse(text []byte) (Document, error) {
	// A document takes less memory than 32 times its text.
	a := laze.NewArena(make([]byte, 64<<10+32*len(text)), math.MaxUint64)
	schema, err := lazejson.Unmarshal[meta.Schema](a, bytes.NewReader(text))
	if err != nil {
		return Document{}, err
	}
	doc := meta.Schema{VIEW: laze.View{Arena: laze.OpenArena(bytes.Clone(a.Bytes())), Offset: schema.VIEW.Offset}}
	// In a list, the document is a level deeper, as it is in the file.
	list := lib.InterfaceSchemas.ParamType(0, 0)
	if invalid := laze.Validate(a, laze.Value{Type: list, Arg: schema.VIEW.Elements(1).Arg()}); invalid != nil {
		// The decode of the list says where the text is too deep. If it finds nothing, the validation had no room.
		a.Reset()
		_, err := lazejson.Decode(a, list, io.MultiReader(strings.NewReader("["), bytes.NewReader(text), strings.NewReader("]")))
		var e *lazejson.Error
		if errors.As(err, &e) {
			e.Offset--
		}
		return Document{}, cmp.Or(err, invalid)
	}
	return Document{schema: doc}, nil
}

// DocumentOf returns the document of l, a compiled package, such as the Compiled of generated code.
// A build of it with the same documents gives l itself.
func DocumentOf(l *laze.Linked) Document { return Document{meta.Schema{VIEW: l.Schema}, l} }

// Package returns the package's name, with its version if it has one.
func (d Document) Package() string { return d.schema.Package().String() }

// Uses returns the name of each package that the document uses, in the order of its aliases. A name
// without a version asks for any version.
func (d Document) Uses() []string {
	uses, ok := d.schema.Uses().Get()
	if !ok {
		return nil
	}
	names := make([]string, 0, uses.Len())
	for _, u := range uses.All() {
		names = append(names, u.Value().String())
	}
	return names
}

// Error is why a build failed: a code, the package whose document is at fault, the RFC 6901 pointer
// of the value at fault in it, and a message, which may be empty (laze spec/schema.md Errors).
type Error struct {
	Package, Code, Pointer, Message string
}

func (e *Error) Error() string {
	s := e.Code + ` at "` + e.Package + "#" + e.Pointer + `"`
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// builtIn are the packages that every build has.
var builtIn = []*laze.Linked{&meta.Compiled, &layout.Compiled, &program.Compiled, &lazehtml.Compiled}

// Build compiles the package of root with those it uses, whose documents are among uses or built in,
// and returns it. laze:schema, laze:layout, laze:program, laze:bundle and laze:html are built in.
//
// A build does no I/O. To load documents as they are named, parse the root, then load each name of
// its Uses that no document has yet, and those of each document loaded in turn. A document of uses
// that the build does not reach is ignored. A build keeps the highest version named on each
// compatibility line (laze spec/schema.md Build). A document at fault is an *Error, whose code is
// "load" for a package that uses lacks.
func Build(root Document, uses ...Document) (*laze.Linked, error) {
	n := int(root.schema.VIEW.Arena.Len())
	for _, d := range uses {
		n += int(d.schema.VIEW.Arena.Len())
	}
	a := wasmlib.NewArena(n)
	roots, err := documents(a, root)
	if err != nil {
		return nil, err
	}
	used, err := documents(a, uses...)
	if err != nil {
		return nil, err
	}
	var fault *Error
	report := laze.ValuesFunc(func(e lib.ResolveError) error {
		fault = &Error{e.Package().String(), e.Code().String(), e.Pointer().String(), e.Message().String()}
		return nil
	})
	res, err := wasmlib.New().Schemas.Build(context.Background(), a, roots, used, report)
	if err != nil {
		return nil, err
	}
	list, ok := res.Ok()
	if !ok {
		return nil, fault
	}
	// A package that the caller has compiled is itself in the result, so its types stay equal.
	known := slices.Clone(builtIn)
	for _, d := range slices.Concat(uses, []Document{root}) {
		if d.linked != nil {
			known = append(known, d.linked)
		}
	}
	held := map[string]*laze.Linked{}
	for _, l := range wasmlib.Closure(known...) {
		held[l.Hash] = l
	}
	built := make([]*laze.Linked, 0, list.Len())
	for _, x := range list.All() {
		imports := make([]*laze.Linked, 0, x.Imports().Len())
		for _, i := range x.Imports().All() {
			imports = append(imports, built[i])
		}
		l := laze.Link(bytes.Clone(x.File().Bytes()), imports)
		if have, ok := held[l.Hash]; ok {
			built = append(built, have)
		} else {
			built = append(built, &l)
		}
	}
	return built[len(built)-1], nil
}

// documents writes the list of docs to a.
func documents(a *laze.Arena, docs ...Document) (lib.MetaSchemaList, error) {
	list, err := lib.NewMetaSchemaList(a, uint32(len(docs)))
	if err != nil {
		return list, err
	}
	for i, d := range docs {
		if err := laze.CopyAt(list.At(uint32(i)), d.schema); err != nil {
			return list, err
		}
	}
	return list, nil
}
