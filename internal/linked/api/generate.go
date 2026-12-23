// Package api holds views generated from schema.json, which library uses.
package api

//go:generate go run laze.build/laze/cmd/laze gen -t ../../../templates/go -D importPath=laze.build/laze/internal/linked -o .. schema.json
