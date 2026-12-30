package lazeschema

import (
	"context"
	"strconv"
	"strings"

	"laze.build/laze"
	"laze.build/laze/internal/lib"
	"laze.build/laze/internal/wasmlib"
)

// Mode is what a template set writes (laze spec/template.md Modes).
type Mode uint8

const (
	// Text writes the value of each hole as it is.
	Text Mode = iota
	// HTML escapes or filters the value of each hole for its place in the HTML.
	HTML
)

// Source is a text that holds defines. Its label names it in errors and means nothing else.
type Source struct {
	Label, Text string
}

// Diagnostic is an error or a warning of a template set: the label of the source at fault and the
// line and column in it, both from 1, or 0 for one of no one place, and a message. One of a member
// of the set's package has no label, and its message starts with the member.
type Diagnostic struct {
	Warning   bool
	Label     string
	Line, Col uint32
	Message   string
}

// String returns the diagnostic as laze check prints it, such as
// "page.tmpl:3:7: warning: an unused define".
func (d Diagnostic) String() string {
	var b strings.Builder
	if d.Label != "" {
		b.WriteString(d.Label)
		if d.Line > 0 {
			b.WriteString(":" + strconv.FormatUint(uint64(d.Line), 10) + ":" + strconv.FormatUint(uint64(d.Col), 10))
		}
		b.WriteString(": ")
	}
	if d.Warning {
		b.WriteString("warning: ")
	}
	b.WriteString(d.Message)
	return b.String()
}

// SetError is why a template set does not compile: each error in it, at least one.
type SetError struct {
	Diagnostics []Diagnostic
}

// Error returns a line for each error.
func (e *SetError) Error() string {
	lines := make([]string, len(e.Diagnostics))
	for i, d := range e.Diagnostics {
		lines[i] = d.String()
	}
	return strings.Join(lines, "\n")
}

// CompileSet compiles the template set of the package pkg from its sources, in mode, and returns
// its .laze file, the one lazeprogram.LoadSet takes (laze spec/template.md), with the warnings of
// the compile. Errors in the set are a *SetError.
func CompileSet(mode Mode, pkg *laze.Linked, sources []Source) ([]byte, []Diagnostic, error) {
	packages := wasmlib.Closure(pkg)
	n := 0
	for _, l := range packages {
		n += int(l.Schema.Arena.Len())
	}
	for _, s := range sources {
		n += len(s.Label) + len(s.Text)
	}
	a := wasmlib.NewArena(n)
	schemas, err := wasmlib.Schemas(a, packages)
	if err != nil {
		return nil, nil, err
	}
	list, err := lib.NewSourceFileList(a, uint32(len(sources)))
	if err != nil {
		return nil, nil, err
	}
	for i, s := range sources {
		label, err := a.NewString(s.Label)
		if err != nil {
			return nil, nil, err
		}
		text, err := a.NewString(s.Text)
		if err != nil {
			return nil, nil, err
		}
		list.At(uint32(i)).SetLabel(label)
		list.At(uint32(i)).SetText(text)
	}
	var found []Diagnostic
	report := laze.ValuesFunc(func(v laze.View) error {
		d := lib.Diagnostic{VIEW: v}
		found = append(found, Diagnostic{d.Severity() == lib.SeverityWarning, d.Label().String(), d.Line(), d.Col(), d.Message().String()})
		return nil
	})
	res, err := wasmlib.New().Templates.Compile(context.Background(), a, schemas, uint32(len(packages)-1), lib.Mode(mode), list, report)
	if err != nil {
		return nil, nil, err
	}
	program, ok := res.Ok()
	if !ok {
		return nil, nil, &SetError{found}
	}
	file := laze.NewArena(make([]byte, a.Len()), 0)
	to, err := program.VALUE().Type.New(file)
	if err == nil {
		err = laze.CopyAt(to, program.VALUE())
	}
	if err != nil {
		return nil, nil, err
	}
	copy(file.Bytes(), laze.ProgramHeader)
	return file.Bytes(), found, nil
}
