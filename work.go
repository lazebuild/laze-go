package laze

import (
	"context"

	"laze.build/laze/internal/arena"
)

// Work is what operations run in: the memory they need while they run, and what checks and renders may
// spend.
//
//	work := laze.Work{Memory: make([]byte, 64<<10)}
//
// Keep one for each goroutine, and pass it to every operation there. An operation takes the memory it
// needs from Memory, and gives it back when it ends. It allocates nothing but an error. The calls that it
// makes run in what it leaves of Memory, so the length of Memory bounds them all together.
//
// Do not copy a Work.
type Work struct {
	// Memory is the memory of the operations. What it holds has no meaning between them. An operation
	// that needs more fails with ErrTooLarge, which says nothing about its values. A check or a render needs
	// about 8 KiB, 16 bytes for each instruction of its largest regex, and a few times the text that its
	// expressions build. A validation needs a quarter of the bytes that its value spans.
	//
	// Code that an operation runs, such as a func, a sink or the body of a loop, may use what Memory is
	// then, and pass the Work on.
	Memory []byte
	// Limits are the limits of each check and each render, with all that it runs. The zero Limits are
	// UntrustedLimits of the size of its values.
	Limits Limits
	// Spent adds up what checks and renders spent, also those that failed.
	Spent Spent

	// The first nargs of args are the arguments of the calls in progress, and the first narenas of
	// arenas are those that Arena returned.
	args    [maxArgs]Arg
	arenas  [maxArenas]Arena
	nargs   uint32
	narenas uint32

	validator validator
}

// maxArgs and maxArenas are the most arguments and arenas of the calls in progress in a Work. They hold
// MaxHeight calls between instances, each with an argument, an output and its reports.
const (
	maxArgs   = 64
	maxArenas = 64
)

// Arena takes size bytes of w.Memory, and returns an empty arena over them that does not grow. It is for
// the values that code needs while it runs, such as the result of a func that it calls:
//
//	found, err := work.Arena(4 << 10)
//
// It is given back when the func, the sink or the loop's body that took it returns. It fails with
// ErrTooLarge if Memory has fewer bytes, or if the calls in progress hold 64 arenas.
func (w *Work) Arena(size uint32) (*Arena, error) {
	if uint64(size) > uint64(len(w.Memory)) || w.narenas == maxArenas {
		return nil, ErrTooLarge
	}
	a := &w.arenas[w.narenas]
	*a = Arena(arena.Over(w.Memory[:size:size]))
	w.narenas++
	w.Memory = w.Memory[size:]
	return a, nil
}

// Loan is what an operation takes back of its Work, after code that it ran in it.
type Loan struct {
	memory  []byte
	limits  Limits
	spent   Spent
	narenas uint32
}

// Lend gives w to code that an operation runs, with memory as its Memory, limits as its Limits and nothing
// Spent, until Return. Only code that writes such an operation needs it. Call and a Sink do it for the code
// that they run.
func (w *Work) Lend(memory []byte, limits Limits) Loan {
	l := Loan{w.Memory, w.Limits, w.Spent, w.narenas}
	w.Memory, w.Limits, w.Spent = memory[:len(memory):len(memory)], limits, Spent{}
	return l
}

// Return ends the loan l: w is as it was, without the arenas that the code took. It returns what the code
// spent, which the operation adds to its own.
func (w *Work) Return(l Loan) Spent {
	spent := w.Spent
	clear(w.arenas[l.narenas:w.narenas])
	w.Memory, w.Limits, w.Spent, w.narenas = l.memory, l.limits, l.spent, l.narenas
	return spent
}

// Call calls member of impl, as impl.Call does. Every call goes through it: it keeps args in work, where
// they last until the call returns, and then gives back what the call took of work. The Sink of an
// argument is afterwards as the call left it.
//
// It fails with ErrTooLarge if the calls in progress in work have more than 64 arguments.
func Call(ctx context.Context, impl Implementation, work *Work, member uint32, args []Arg, out View) error {
	at := work.nargs
	if len(args) > maxArgs-int(at) {
		return ErrTooLarge
	}
	held := work.args[at:][:len(args):len(args)]
	copy(held, args)
	for i := range held {
		held[i].Sink.work = work
	}
	work.nargs += uint32(len(args))
	l := work.Lend(work.Memory, work.Limits)
	defer func() {
		for i := range held {
			if k := held[i].Kind; k == ArgSink || k == ArgValues {
				held[i].Sink.work = args[i].Sink.work
				args[i].Sink = held[i].Sink
			}
		}
		clear(held)
		work.nargs = at
		work.Spent.Add(work.Return(l))
	}()
	return impl.Call(ctx, work, member, held, out)
}
