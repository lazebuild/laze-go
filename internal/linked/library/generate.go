// Package library holds views generated from schema.json, which uses api. Its package links api's.
package library

//go:generate go run laze.build/laze/cmd/laze gen -t ../../../templates/go -D importPath=laze.build/laze/internal/linked -use ../api/schema.json -L example:api=laze.build/laze/internal/linked/api -o .. schema.json
