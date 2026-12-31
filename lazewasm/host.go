package lazewasm

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"sync"

	"laze.build/laze"
	"laze.build/laze/internal/abi"
	"laze.build/laze/internal/arena"
)

// Guest is an instance of a guest module, as the wasm runtime that runs it gives it. A core value
// is a uint64: an i32 or an f32 in the low 32 bits, an i64, or an f64 as its bits.
type Guest interface {
	// Memory returns the guest's memory. A call into the guest can grow it, and then the bytes of
	// an earlier call of Memory are stale.
	Memory() []byte
	// Realloc calls the export cabi_realloc, which returns 0 for a buffer that the guest can't give.
	Realloc(ctx context.Context, old, oldSize, align, newSize uint32) (uint32, error)
	// Func calls the export of member of x with params, and returns its core result, or 0 for none.
	Func(ctx context.Context, x laze.Interface, member uint32, params []uint64) (uint64, error)
}

// Host is the host's side of the call ABI for one instance of a guest: Export gives the guest's
// exports, and Serve serves the calls of its imports. FdWrite and FdRead serve what the guest writes to the
// sinks and reads from the sources of the call in progress.
//
// Calls run one at a time, and one that arrives during another fails busy. A guest that traps or
// breaks the ABI is broken, and every later call fails. Goroutines may share a Host.
type Host struct {
	guest Guest
	// mu is held by a call of an export, and guards what follows.
	mu sync.Mutex
	// broken is why the instance is broken, once it is.
	broken string
	// a is the arena of the call in progress, or nil. Its Call has the error of a call that fails and does not break
	// the instance, from when it fails.
	a *arena.Arena
	// running is whether the guest runs its export, and not cabi_realloc, so that it may call an import.
	running bool
	params  [abi.MaxParams]uint64 // the call's core params
	// ports are the sinks and the sources of the call, of which the first open are open.
	ports [laze.MaxParams]port
	open  uint32
	// args are the arenas of the arguments of an import, in the guest's memory, and value that of a value that the
	// guest puts to a sink.
	args  [abi.MaxMemory]laze.Arena
	value laze.Arena
}

// NewHost returns the host's side of guest.
func NewHost(guest Guest) *Host { return &Host{guest: guest} }

// Export returns x, an interface that the guest exports, as an implementation. A call copies each argument into
// the guest. Then it validates the result where the guest has it, and copies it out. The guest's calls of its
// imports run in the arena of the call.
//
// The caller of Export has compared the guest's func hashes of x's members with x's own (laze spec/abi.md
// Link check).
func (h *Host) Export(x laze.Interface) laze.Implementation { return &export{h, x} }

var errBusy = &laze.CallError{Code: "busy"}

type export struct {
	h *Host
	x laze.Interface
}

func (e *export) Interface() laze.Interface { return e.x }

func (e *export) Run(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	h := e.h
	if !h.mu.TryLock() {
		return 0, errBusy
	}
	defer func() {
		h.a = nil
		h.mu.Unlock()
	}()
	if h.broken != "" {
		return 0, abi.Failed("the instance is broken: " + h.broken)
	}
	h.broken = "a call of it panicked" // unless it returns
	h.a = (*arena.Arena)(a)
	bits, err := h.run(ctx, e.x, member, args)
	if h.broken = ""; err != nil {
		// What a runtime adds to an error of Serve or FdWrite is not part of the message.
		if e := (*laze.CallError)(nil); errors.As(err, &e) {
			err = e
		}
		h.broken = strings.TrimPrefix(err.Error(), "call_failed: ")
		err = abi.Failed(h.broken)
	}
	return bits, err
}

// run calls the guest's export of member of x, and frees the regions that it gave the guest and the result's. An
// error breaks the instance.
func (h *Host) run(ctx context.Context, x laze.Interface, member uint32, args []laze.Arg) (r uint64, err error) {
	c := h.a.Call()
	var given [abi.MaxMemory + 1]region
	n, k, open := 0, 0, uint32(0)
	for j, arg := range args {
		switch t := x.ParamType(member, uint32(j)); t.Pass() {
		case laze.PassBits:
			h.params[n] = abi.Core(t, arg.Bits)
			n++
		case laze.PassPlace, laze.PassRange:
			if given[k], err = h.give(ctx, t, arg); err != nil {
				return 0, err
			}
			h.params[n], h.params[n+1] = uint64(given[k].ptr), uint64(given[k].n)
			n, k = n+2, k+1
		default:
			h.ports[open] = port{h: h, stream: arg.Stream, of: t.Elem()}
			h.params[n] = uint64(FirstPort + open)
			n, open = n+1, open+1
		}
	}
	defer clear(h.ports[:open])
	if c.Err == nil {
		h.open, h.running = open, true
		r, err = h.guest.Func(ctx, x, member, h.params[:n])
		h.open, h.running = 0, false
		if err == nil && c.Err == nil && slices.ContainsFunc(h.ports[:open], func(p port) bool { return p.have > 0 }) {
			err = abi.Failed("a sink of values ends inside a value")
		}
		if err == nil {
			r, given[k], err = h.result(x, member, r)
		}
		if err != nil {
			return 0, err
		}
	}
	// The last region first, so a guest that gives its regions from a stack takes each back at once.
	for _, g := range slices.Backward(given[:]) {
		if g.ptr != 0 {
			if _, err := h.guest.Realloc(ctx, g.ptr, g.n, 1, 0); err != nil {
				return 0, err
			}
		}
	}
	return r, nil
}

// give copies the value x of type t to a buffer of the guest, pays for the copy, and returns where that is. It gives
// none to a call that failed. The call fails if there is no room for it, or too few steps. An error breaks the instance.
func (h *Host) give(ctx context.Context, t laze.Type, x laze.Arg) (region, error) {
	c, start := h.a.Call(), h.a.Len()
	if c.Err != nil {
		return region{}, nil
	}
	defer h.a.Truncate(start)
	var b []byte
	if b, c.Err = abi.Lower(t, (*laze.Arena)(h.a), x); c.Err == nil && abi.Raw(t) && !h.a.PayBytes(uint64(len(b))) {
		c.Err = laze.ErrCostLimit
	}
	if c.Err != nil {
		return region{}, nil
	}
	ptr, err := h.guest.Realloc(ctx, 0, 0, 1, uint32(len(b)))
	if err != nil {
		return region{}, err
	}
	if ptr == 0 {
		c.Err = cmp.Or(c.Err, laze.ErrTooLarge)
		return region{}, nil
	}
	to, err := regionAt(h.guest.Memory(), ptr, uint64(len(b)))
	copy(to, b)
	return region{ptr, uint32(len(b))}, err
}

// result returns the bits of the result of member of x whose core result is r, and the region that the guest holds for
// one in memory, which it adds to the values of the arena. A call that failed does not read its result, and its guest
// may give 0 for one in memory, which is then no pair.
func (h *Host) result(x laze.Interface, member uint32, r uint64) (bits uint64, held region, err error) {
	a, c := (*laze.Arena)(h.a), h.a.Call()
	t, ok := x.MemberType(member)
	switch {
	case !ok:
		return 0, held, nil
	case t.Pass() == laze.PassBits:
		if bits = abi.Core(t, r); c.Err == nil && !t.ValidBits(bits) {
			err = abi.Failed("the result is not a value of its type")
		}
		return bits, held, err
	}
	if c.Err != nil && r == 0 {
		return 0, held, nil
	}
	held, b, err := pair(h.guest.Memory(), uint32(r))
	if err != nil || c.Err != nil {
		return 0, held, err
	}
	if bits, err = abi.Lift(t, a, b); spent(err) {
		c.Err, err = err, nil
	}
	return bits, held, err
}

// spent reports whether err is for want of room or steps in the arena of the call, which is no fault of the guest.
func spent(err error) bool { return err == laze.ErrTooLarge || err == laze.ErrCostLimit }

// Serve serves the guest's call of its import of member of impl's interface. params are its core
// params, with the address of the pair last for a result in memory, and Serve returns its core
// result, or 0 for none. An error is a trap: the runtime unwinds the guest with it.
//
// It checks each argument in memory in the guest's memory, runs impl in the arena of the call of the export,
// and copies a result in memory into a buffer of the guest. If the import fails, also for an argument or for want of
// room for its result, the call fails with that error. Then Serve gives 0 and writes no pair, and an import after it
// runs nothing and gives the same. An import in cabi_realloc fails busy, and so does one outside a call of an export,
// as in _initialize, which is a trap.
func (h *Host) Serve(ctx context.Context, impl laze.Implementation, member uint32, params []uint64) (uint64, error) {
	if h.a == nil {
		return 0, errBusy
	}
	c, start := h.a.Call(), h.a.Len()
	if c.Err == nil && !h.running {
		c.Err = errBusy
	}
	if c.Err != nil {
		return 0, nil
	}
	h.running = false
	defer func() {
		h.running = true
		h.a.Truncate(start)
	}()
	x, a, mem := impl.Interface(), (*laze.Arena)(h.a), h.guest.Memory()
	n := x.Params(member)
	var args [laze.MaxParams]laze.Arg
	i, k := 0, 0
	for j := range n {
		t := x.ParamType(member, j)
		switch t.Pass() {
		case laze.PassBits:
			args[j].Bits = abi.Core(t, params[i])
			i++
		case laze.PassPlace, laze.PassRange:
			b, err := regionAt(mem, uint32(params[i]), uint64(uint32(params[i+1])))
			if c.Err = err; err == nil {
				if args[j], err = abi.Arg(t, b, &h.args[k]); err != nil {
					c.Err = abi.Failed(x.Name() + "." + x.MemberName(member) + "'s argument " + x.ParamName(member, j) + ": " + err.Error())
				}
			}
			i, k = i+2, k+1
		default:
			p := h.port(uint32(params[i]))
			if args[j].Stream = p.stream; p.stream == nil {
				c.Err = abi.Failed("an fd that the host did not open for the call")
			} else if p.have > 0 {
				c.Err = abi.Failed("a sink of values passed inside a value")
			}
			i++
		}
		if c.Err != nil {
			return 0, nil
		}
	}
	bits, err := laze.Call(ctx, a, impl, member, args[:n])
	c.Err = cmp.Or(c.Err, err)
	t, ok := x.MemberType(member)
	if ok && t.Pass() != laze.PassBits {
		r, err := h.give(ctx, t, laze.Arg{Arena: a, Bits: bits})
		if err != nil || c.Err != nil {
			return 0, err
		}
		to, err := regionAt(h.guest.Memory(), uint32(params[i]), 8)
		if err != nil {
			return 0, err
		}
		binary.LittleEndian.PutUint32(to, r.ptr)
		binary.LittleEndian.PutUint32(to[4:], r.n)
		return 0, nil
	}
	if c.Err != nil || !ok {
		return 0, nil
	}
	return abi.Core(t, bits), nil
}
