package arena

// Work is the memory of a laze.Work: the free space of an arena that holds no values, and what the
// operations in it keep from one to the next.
type Work struct {
	Arena
	busy bool
	// Validator is laze.Validate's frame stack, and Program is the state of lazeprogram's runs. The
	// first operation that needs one makes it.
	Validator, Program any
}

// Start readies w for an operation that takes at most size bytes, or any if size is 0. It panics if
// one runs in w already, whose memory this one would write over.
func (w *Work) Start(size uint32) {
	if w.busy {
		panic("laze: a Work used by two operations at once")
	}
	if w.max != size {
		w.Reset()
		w.max = size
	}
}

// Begin marks w as in use until End, for an operation that runs its caller's code before it ends.
func (w *Work) Begin() { w.busy = true }

// End ends what Begin started.
func (w *Work) End() { w.busy = false }
