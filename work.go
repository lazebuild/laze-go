package laze

import (
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/valid"
)

// Work is the memory that an operation needs while it runs: a call, a validation, a check or JSON. The
// zero Work is ready to use. It holds no values, so there is nothing in it to read or to reset.
//
// Keep one for each goroutine and pass it to every operation there, so that a warm one allocates
// nothing. Do not copy it after its first use. A check, a render or an encode uses it until it ends, and
// a sink or a loop body that starts another operation in it panics.
type Work struct {
	// Max is the most bytes an operation may take, or 0 for no limit. One that needs more fails with
	// ErrTooLarge, which says nothing about its values.
	Max uint32
	// Limits, if not nil, are the limits of each check and each render. If nil, they are
	// UntrustedLimits of the size of its values.
	Limits *Limits
	// Spent adds up what checks and renders spent, also those that failed.
	Spent Spent

	mem  arena.Work
	args *argFrame
}

// start returns w's memory for an operation that starts in it.
func (w *Work) start() *arena.Work {
	w.mem.Start(w.Max)
	return &w.mem
}

func init() { valid.Work = func(w any) *arena.Work { return w.(*Work).start() } }
