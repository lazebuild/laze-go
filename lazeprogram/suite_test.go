package lazeprogram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/program"
)

// programCase is a case of laze/conformance/program, which its README.md describes. It is a load of
// File when that is set, and otherwise a check of a value with its bundle's program.
type programCase struct {
	Bundle int
	Type   string
	Arena  string
	Root   uint32
	Limits limits
	// Violations and Error are a check's, or Error a load's.
	Violations []violation
	Error      *struct{ Code, Path string }
	Steps      uint64
	File       string
}

// limits are those of the arena that a case runs in.
type limits struct{ Steps *uint64 }

// steps returns the steps of the arena.
func (l limits) steps() uint64 {
	if l.Steps == nil {
		return 1 << 25
	}
	return *l.Steps
}

// violation is a Violation copied out of a check, with the message eval_error if its rule failed to
// evaluate, as the suites write it.
type violation struct{ Path, Rule, Message string }

func violationOf(v Violation) violation {
	f := violation{v.Path(), v.Rule.String(), v.Message.String()}
	if v.EvalError {
		f.Message = "eval_error"
	}
	return f
}

// checked is what a check found and the steps it took, as the suites write it.
type checked struct {
	Violations  []violation
	Limit, Path string
	Steps       uint64
}

// runCheck checks v with r in memory and steps, as the suites write what it found.
func runCheck(r *Rules, memory []byte, steps uint64, v laze.Value) (checked, error) {
	var got checked
	a := laze.NewArena(memory, steps)
	for x, err := range r.Check(a, v) {
		var le *CheckError
		switch {
		case errors.As(err, &le):
			got.Limit, got.Path = "cost_limit", le.Path
		case err != nil:
			return got, err
		default:
			got.Violations = append(got.Violations, violationOf(x))
		}
	}
	got.Steps = steps - a.Steps()
	return got, nil
}

// TestProgramSuite runs every case of laze/conformance/program but template.json on the machine.
// The violations or limit, and the steps taken, must be those the suite records.
func TestProgramSuite(t *testing.T) {
	files, err := filepath.Glob("../.laze/conformance/program/*.json")
	if err == nil && len(files) == 0 {
		err = errors.New("no program suite in .laze/conformance/program")
	}
	if err != nil {
		t.Fatal(err)
	}
	n, fails := 0, 0
	for _, f := range files {
		// template.json is a template suite, which TestCompiledTemplateSuite runs.
		if filepath.Base(f) == "template.json" {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var suite struct {
			Bundles []lazetest.Bundle
			Cases   []programCase
		}
		if err := json.Unmarshal(data, &suite); err != nil {
			t.Fatal(err)
		}
		// One load serves every case.
		ls := lazetest.LinkBundles(t, suite.Bundles)
		packages := lazetest.Must(Load(ls...))
		for i, c := range suite.Cases {
			n++
			var msg string
			if c.File != "" {
				msg = loadCase(t, &c)
			} else {
				msg = runCase(t, packages, ls[c.Bundle], &c)
			}
			if msg != "" {
				if fails++; fails <= 50 {
					t.Errorf("%s case %d: %s", filepath.Base(f), i, msg)
				}
			}
		}
	}
	if fails > 0 {
		t.Errorf("%d of %d cases fail", fails, n)
	}
	t.Logf("%d cases", n)
}

// loadCase links c.File as generated code does, and returns how its error disagrees with the suite's, or
// "".
func loadCase(t *testing.T, c *programCase) (msg string) {
	defer func() {
		switch r := recover(); {
		case (r != nil) != (c.Error != nil), r != nil && !strings.Contains(fmt.Sprint(r), c.Error.Code):
			msg = fmt.Sprintf("got %v, want %v", r, c.Error)
		}
	}()
	laze.Link(lazetest.Unhex(t, c.File), nil)
	return ""
}

// runCase runs c and returns how it disagrees with the suite, or "".
func runCase(t *testing.T, packages *Packages, l *laze.Linked, c *programCase) string {
	ty, ok := l.Lookup(c.Type)
	if !ok {
		t.Fatalf("no type %s", c.Type)
	}
	raw := lazetest.Unhex(t, c.Arena)
	v := ty.At(laze.View{Arena: laze.OpenArena(raw), Offset: c.Root})
	memory := make([]byte, 1<<20)
	r := packages.Rules(ty)
	got, err := runCheck(r, memory, c.Limits.steps(), v)
	if err != nil {
		return err.Error()
	}
	want := checked{Violations: c.Violations, Steps: c.Steps}
	if c.Error != nil {
		want.Limit, want.Path = c.Error.Code, c.Error.Path
	}
	if len(want.Violations) == 0 {
		want.Violations = nil
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Sprintf("got %+v, want %+v", got, want)
	}
	// A check that finds nothing allocates nothing. Averaging
	// over 10 runs hides only an allocation of another goroutine of the process.
	if len(got.Violations) == 0 && got.Limit == "" {
		work := laze.NewArena(memory, 1<<30)
		if n := testing.AllocsPerRun(10, func() {
			for range r.Check(work, v) {
			}
		}); n > 0 {
			return fmt.Sprintf("%v allocations", n)
		}
	}
	return ""
}

// TestBindSuite runs laze/conformance/interfaces/bind.json, which its README.md describes, with a set whose program
// imports the interfaces of a case and calls their members.
func TestBindSuite(t *testing.T) {
	type ref struct {
		Schema    int
		Interface string
		Members   []string
	}
	var suite struct {
		Schemas []string
		Cases   []struct {
			Name           string
			Imports, Given []ref
			Bound          [][]uint32
			Error          *laze.BindError
		}
	}
	lazetest.ReadSuite(t, "interfaces/bind.json", &suite)
	var linked []*laze.Linked
	for _, doc := range suite.Schemas {
		linked = append(linked, lazetest.Must(lazetest.Build(doc, lazetest.NoDocuments)))
	}
	packages := lazetest.Must(Load(linked...))
	for _, c := range suite.Cases {
		a := lazetest.Arena()
		p := lazetest.Must(program.NewProgram(a))
		p.SetVersion(Version)
		links := lazetest.Must(program.NewStringList(a, uint32(len(c.Imports))))
		imports := lazetest.Must(program.NewImportList(a, uint32(len(c.Imports))))
		var members [][2]uint32 // the import and the member of each func
		for k, r := range c.Imports {
			l := linked[r.Schema]
			links.Set(uint32(k), lazetest.Must(a.NewString(l.Hash)))
			x, _ := l.Interface(r.Interface)
			imports.At(uint32(k)).SetLink(uint32(k) + 1)
			imports.At(uint32(k)).SetInterface(x.Index)
			for _, name := range r.Members {
				member, _ := x.Member(name)
				members = append(members, [2]uint32{uint32(k), member})
			}
		}
		p.SetLinks(links)
		p.SetImports(imports)
		hosts := lazetest.Must(program.NewHostList(a, uint32(len(members))))
		for j, m := range members {
			hosts.At(uint32(j)).SetImport(m[0])
			hosts.At(uint32(j)).SetMember(m[1])
		}
		p.SetHosts(hosts)
		set := lazetest.Must(packages.LoadSet(append([]byte(laze.ProgramHeader), a.Bytes()[laze.Reserved:]...)))
		var given []laze.Implementation
		for _, r := range c.Given {
			x, _ := linked[r.Schema].Interface(r.Interface)
			given = append(given, declared{x})
		}
		in, err := Instantiate(t.Context(), new(laze.Arena), set, given...)
		var bound [][]uint32
		if err == nil {
			callees := in.callees
			for _, r := range c.Imports {
				var found []uint32
				for _, c := range callees[:len(r.Members)] {
					found = append(found, c.member)
				}
				bound, callees = append(bound, found), callees[len(r.Members):]
			}
		}
		failed, _ := errors.AsType[*laze.BindError](err)
		if !reflect.DeepEqual(bound, c.Bound) || !reflect.DeepEqual(failed, c.Error) {
			t.Errorf("%s: %v, %v, want %v, %v", c.Name, bound, err, c.Bound, c.Error)
		}
	}
}

// declared is an implementation of an interface that is never called.
type declared struct{ x laze.Interface }

func (d declared) Interface() laze.Interface { return d.x }

func (d declared) Run(context.Context, *laze.Arena, uint32, []laze.Arg) (uint64, error) {
	return 0, nil
}
