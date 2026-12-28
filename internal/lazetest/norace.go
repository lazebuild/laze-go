//go:build !race

package lazetest

// Race reports whether the race detector is on, which allocates in some runs.
const Race = false
