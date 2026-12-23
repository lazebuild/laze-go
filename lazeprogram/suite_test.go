package lazeprogram

import (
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
)

// programCase is a case of laze/conformance/program, which its README.md describes. It is a load of
// File when that is set, and otherwise a check of a value with its bundle's program.
type programCase struct {
	Bundle int
	Type   string
	Arena  string
	Root   uint32
	// Violations and Error are a check's, or Error a load's.
	Violations []violation
	Error      *struct{ Code, Path string }
	Steps      uint64
	Bytes      uint64
	File       string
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

// checked is what a check found and spent, as the suites write it.
type checked struct {
	Violations  []violation
	Limit, Path string
	Steps       uint64
	Bytes       uint64
}

// runCheck checks v with r in work, as the suites write what it found.
func runCheck(r *Rules, work *laze.Arena, v laze.Value) (checked, error) {
	var got checked
	var spent laze.Spent
	for x, err := range (CheckOptions{Spent: &spent}).Check(r, work, v) {
		var le *CheckError
		switch {
		case errors.As(err, &le):
			got.Limit, got.Path = string(le.Limit), le.Path
		case err != nil:
			return got, err
		default:
			got.Violations = append(got.Violations, violationOf(x))
		}
	}
	got.Steps, got.Bytes = spent.Steps, spent.Bytes
	return got, nil
}

// TestProgramSuite runs every case of laze/conformance/program but template.json on the machine.
// The violations or limit, and the steps and bytes spent, must be those the suite records.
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
		// template.json is a template suite, which TestTemplateSuite runs from sources.
		if filepath.Base(f) == "template.json" {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var suite struct {
			Bundles []struct {
				Hash    string
				Imports []int
				File    string
			}
			Cases []programCase
		}
		if err := json.Unmarshal(data, &suite); err != nil {
			t.Fatal(err)
		}
		ls := make([]*laze.Linked, len(suite.Bundles))
		for i, s := range suite.Bundles {
			var imports []*laze.Linked
			for _, j := range s.Imports {
				imports = append(imports, ls[j])
			}
			l := laze.Link(lazetest.Unhex(t, s.File), imports)
			ls[i] = &l
		}
		for i, c := range suite.Cases {
			n++
			var msg string
			if c.File != "" {
				msg = loadCase(t, &c)
			} else {
				msg = runCase(t, ls[c.Bundle], &c)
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
	t.Logf("%d cases, none skipped", n)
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
func runCase(t *testing.T, l *laze.Linked, c *programCase) string {
	ty, ok := l.Lookup(c.Type)
	if !ok {
		t.Fatalf("no type %s", c.Type)
	}
	raw := lazetest.Unhex(t, c.Arena)
	a := laze.MakeArena(raw, uint32(len(raw)))
	v := laze.Value{Type: ty, View: laze.View{Arena: &a, Offset: c.Root}}
	var work laze.Arena
	r, err := NewRules(ty)
	if err != nil {
		t.Fatal(err)
	}
	got, err := runCheck(r, &work, v)
	if err != nil {
		return err.Error()
	}
	want := checked{Violations: c.Violations, Steps: c.Steps, Bytes: c.Bytes}
	if c.Error != nil {
		want.Limit, want.Path = c.Error.Code, c.Error.Path
	}
	if len(want.Violations) == 0 {
		want.Violations = nil
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Sprintf("got %+v, want %+v", got, want)
	}
	// A check that finds nothing allocates nothing once the work arena has grown. Averaging
	// over 10 runs hides only an allocation of another goroutine of the process.
	if len(got.Violations) == 0 && got.Limit == "" {
		if n := testing.AllocsPerRun(10, func() {
			for range r.Check(&work, v) {
			}
		}); n > 0 {
			return fmt.Sprintf("%v allocations", n)
		}
	}
	return ""
}
