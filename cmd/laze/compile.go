package main

import (
	"errors"
	"fmt"
	"os"

	"laze.build/laze/internal/lazegen"
	"laze.build/laze/lazeschema"
)

const (
	checkUsage   = "usage: laze check [--html] -t <template dir> [-use file]..."
	compileUsage = "usage: laze compile [--html] -t <template dir> [-use file]... -o <out>"
)

// compile is laze check, or with write laze compile, given its arguments after the command. It
// prints each warning to stderr.
func compile(write bool, args []string) error {
	usage := checkUsage
	if write {
		usage = compileUsage
	}
	mode, dir, out := lazeschema.Text, "", ""
	var uses []string
	for len(args) > 0 {
		if args[0] == "--html" && mode == lazeschema.Text {
			mode, args = lazeschema.HTML, args[1:]
			continue
		}
		if len(args) < 2 {
			return errors.New(usage)
		}
		switch {
		case args[0] == "-t" && dir == "":
			dir = args[1]
		case args[0] == "-use":
			uses = append(uses, args[1])
		case args[0] == "-o" && write && out == "":
			out = args[1]
		default:
			return errors.New(usage)
		}
		args = args[2:]
	}
	if dir == "" || write != (out != "") {
		return errors.New(usage)
	}
	set, err := lazegen.ReadTemplateSet(dir)
	if err != nil {
		return err
	}
	docs, err := lazegen.ReadDocuments(uses)
	if err != nil {
		return err
	}
	file, warnings, err := set.Compile(mode, docs)
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, w)
	}
	if err != nil || !write {
		return err
	}
	return lazegen.WriteFiles(lazegen.File{Path: out, Data: file})
}
