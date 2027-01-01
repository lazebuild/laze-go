// Package kinds holds the types generated from schema.json, which declares one of each kind with a Go type of its
// own, for tests of the funcs that take and return any generated type.
package kinds

//go:generate go run laze.build/laze/cmd/laze gen -t ../../templates/go -D importPath=laze.build/laze/internal -o .. schema.json
