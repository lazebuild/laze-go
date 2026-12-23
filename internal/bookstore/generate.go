// Package bookstore holds views generated from schema.json, for tests of the generated API.
package bookstore

//go:generate go run laze.build/laze/cmd/laze gen -t ../../templates/go -D importPath=laze.build/laze/internal -o .. schema.json
