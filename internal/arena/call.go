package arena

// Call is the state of a call. An arena has one for each depth, and makes it once.
//
// What a call adds belongs to it until it ends, and then to the code that made it. That code can drop it, by a
// truncate or because the call failed.
type Call struct {
	// OK is whether the call succeeded. If not, what it added is dropped when it ends.
	OK bool
	// Checked is whether the result is checked already.
	Checked bool
	// Refused is whether Err came from a sink or a source, and is not that of a value that the call put.
	Refused bool
	// Err is why the call fails whatever its code returns, or nil. No sink or source that it was given runs after that.
	Err error
	// Text is a string that the call gathers.
	Text Text
	// State is what package laze keeps.
	State any
	// Start is the end of the values when the call started, and top the start of the stack. The call can't drop what
	// is before and after them.
	Start, top uint32
	depth      uint8
	_          [48]byte // up to a multiple of cacheLine
}

// Enter starts a call, which has to end with a deferred Leave. It returns nil if that would be more than MaxDepth
// deep, or if the arena is shut.
func (a *Arena) Enter() *Call {
	if a.outside+a.depth == MaxDepth || a.shut != 0 {
		return nil
	}
	if int(a.depth) == len(a.calls) {
		a.calls = append(a.calls, &Call{depth: a.depth + 1})
	}
	c := a.calls[a.depth]
	a.depth++
	c.OK, c.Checked, c.Err, c.Refused = false, false, nil, false
	c.Start, c.top = a.lo, a.hi
	return c
}

// Leave ends c, and the calls in it that a panic ended.
func (a *Arena) Leave(c *Call) {
	if a.depth < c.depth || a.shut != 0 {
		panic("laze: an operation ends inside another one of its arena")
	}
	a.depth, a.hi = c.depth-1, c.top
	if !c.OK {
		a.lo = c.Start
	}
}

// Call returns the call that runs.
func (a *Arena) Call() *Call { return a.calls[a.depth-1] }

// Shut runs f, code that has no use of a, such as that of a sink. Meanwhile a has no room and makes no calls, and keeps
// what it has. So code that has a all the same can't harm the operation that f runs in.
func (a *Arena) Shut(f func() error) error {
	if a.shut != 0 {
		return f()
	}
	a.shut, a.hi = a.hi, a.lo
	defer func() { a.shut, a.hi = 0, a.shut }()
	return f()
}

// Sub runs f with an empty arena over the free bytes, which has the steps of a, and whose calls nest as if they
// were in a. Meanwhile a is shut. After it, code that kept sub finds no room there.
func (a *Arena) Sub(f func(sub *Arena) error) error {
	sub := Make(a.Free(), a.steps)
	sub.outside = a.outside + a.depth
	defer func() {
		a.steps = min(a.steps, sub.steps)
		sub = Arena{}
	}()
	return a.Shut(func() error { return f(&sub) })
}
