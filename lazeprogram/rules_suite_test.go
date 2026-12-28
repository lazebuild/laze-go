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
	"laze.build/laze/lazejson"
)

// This is the rules suite in laze/conformance/rules, which its README.md describes.

const rulesSuiteDir = "../.laze/conformance/rules"

type rulesSuiteCase struct {
	Name, Schema, Type, Input string
	Imports                   map[string]string
	Pad                       [2]uint32
	Violations                []violation
	Error                     *struct{ Code, Path string }
	Steps, Bytes              uint64
}

// run checks a case and returns how it disagrees with the suite, or "".
func (c *rulesSuiteCase) run() string {
	l, err := lazetest.Build(c.Schema, func(name string) ([]byte, error) {
		doc, ok := c.Imports[name]
		if !ok {
			return nil, errors.New("no import " + name)
		}
		return []byte(doc), nil
	})
	if err != nil {
		return fmt.Sprintf("build: %v", err)
	}
	t, ok := l.Lookup(c.Type)
	if !ok {
		return "no type " + c.Type
	}
	a := new(laze.Arena)
	if _, err := a.New(c.Pad[0], 1); err != nil {
		return err.Error()
	}
	v, err := new(lazejson.Codec).Unmarshal(t, []byte(c.Input), a)
	if err != nil {
		return fmt.Sprintf("decode: %v", err)
	}
	if _, err := a.New(c.Pad[1], 1); err != nil {
		return err.Error()
	}
	r, err := NewRules(t)
	if err != nil {
		return err.Error()
	}
	work := laze.Work{Memory: make([]byte, 1<<20)}
	got, err := runCheck(r, &work, v)
	if err != nil {
		return fmt.Sprintf("check: %v", err)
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
	return ""
}

func TestRulesSuite(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(rulesSuiteDir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatal(fmt.Errorf("no suite in %s: %v", rulesSuiteDir, err))
	}
	var errs []string
	n := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var suite struct{ Cases []rulesSuiteCase }
		if err := json.Unmarshal(data, &suite); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, c := range suite.Cases {
			n++
			if msg := c.run(); msg != "" {
				errs = append(errs, fmt.Sprintf("%s: %s: %s", filepath.Base(f), c.Name, msg))
			}
		}
	}
	if len(errs) > 0 {
		t.Errorf("%d of %d cases fail:\n%s", len(errs), n, strings.Join(errs, "\n"))
	}
}
