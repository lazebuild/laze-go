package arena

// Call is the state of a call. An arena has one for each depth, and makes it once.
//
// What a call adds belongs to it until it ends, and then to the code that made it. That code can drop it, by a
// truncate or because the call failed. What a sink or a source adds belongs to the code that supplied it. So
// that raises the base of each call since, and no such call can drop it.
type Call struct {
	// OK is whether the call succeeded. If not, what it added is dropped when it ends.
	OK bool
	// Checked is whether the result is checked already.
	Checked bool
	// Refused is whether Err came from a sink or a source, and is not that of a value that the call put.
	Refused bool
	// Err is why the call fails whatever its code returns, or nil. No sink or source runs after that.
	Err error
	// Text is a string that the call gathers.
	Text Text
	// State is what package laze keeps.
	State any
	// start is the end of the values when the call started. base is the end of those that it can't drop, and top
	// the start of the stack that it can't.
	start, base, top uint32
	depth            uint8
	_                [48]byte // up to a multiple of cacheLine
}

// Enter starts a call, which has to end with a deferred Leave. It returns nil if that would be more than MaxDepth
// deep.
func (a *Arena) Enter() *Call {
	if a.outside+a.depth == MaxDepth {
		return nil
	}
	if int(a.depth) == len(a.calls) {
		a.calls = append(a.calls, &Call{depth: a.depth + 1})
	}
	c := a.calls[a.depth]
	a.depth++
	c.OK, c.Checked, c.Err, c.Refused = false, false, nil, false
	c.start, c.base, c.top = a.lo, a.lo, a.hi
	return c
}

// Leave ends c, and the calls in it that a panic ended.
func (a *Arena) Leave(c *Call) {
	if a.depth < c.depth {
		panic("laze: an operation ends inside another one of its arena")
	}
	a.depth, a.hi = c.depth-1, c.top
	if !c.OK {
		a.Truncate(c.start)
	}
}

// Call returns the call that runs.
func (a *Arena) Call() *Call { return a.calls[a.depth-1] }

// Run runs f as a call, and returns its error, or the Err of the call. What f added is dropped if it fails.
func (a *Arena) Run(f func() error) error {
	c := a.Enter()
	if c == nil {
		return ErrTooLarge
	}
	defer a.Leave(c)
	err := f()
	if c.Err != nil {
		err = c.Err
	}
	c.OK = err == nil
	return err
}

// Sub runs f with an empty arena over the free bytes, which has the steps of a, and whose calls nest as if they
// were in a. Meanwhile a has no room, so code that has both can't write to the same bytes. After it, code that
// kept sub finds no room there.
func (a *Arena) Sub(f func(sub *Arena) error) error {
	sub, end := Make(a.Free(), a.steps), a.hi
	sub.outside = a.outside + a.depth
	a.hi = a.lo
	defer func() {
		a.hi, a.steps = end, min(a.steps, sub.steps)
		sub = Arena{}
	}()
	return a.Run(func() error { return f(&sub) })
}
