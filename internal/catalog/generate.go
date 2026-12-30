// Package catalog holds the views and interface code generated from laze/conformance/gen's
// catalog.json, for tests of calls.
package catalog

//go:generate go run laze.build/laze/cmd/laze gen -t ../../templates/go -D importPath=laze.build/laze/internal -L laze:html=laze.build/laze/lazehtml -o .. ../../.laze/conformance/gen/catalog.json
