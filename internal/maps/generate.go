// Package maps holds views generated from schema.json, a map of each key kind, for tests of
// generated map search and insertion.
package maps

//go:generate go run laze.build/laze/cmd/laze gen -t ../../templates/go -D importPath=laze.build/laze/internal -o .. schema.json
