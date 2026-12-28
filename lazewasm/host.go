package lazewasm

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
)

// maxParams is the most core params of a func, with the address of a result's pair, and maxMemory
// the most of its params that are in memory.
const (
	maxParams = 17
	maxMemory = 8
)

// Guest is an instance of a guest module, as the wasm runtime that runs it gives it. A core value
// is a uint64: an i32 or an f32 in the low 32 bits, an i64, or an f64 as its bits.
type Guest interface {
	// Memory returns the guest's memory. A call into the guest can grow it, and then the bytes of
	// an earlier call of Memory are stale.
	Memory() []byte
	// Realloc calls the export cabi_realloc.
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
	mu    sync.Mutex
	ports ports
	// copies are the arenas of the arguments that are not contained, copied.
	copies [maxMemory]laze.Arena
	params [maxParams]uint64 // the call's core params
	// broken is why the instance is broken, once it is.
	broken string
	// work is that of the call while the guest's export runs, for an import that it calls. That call takes
	// it, so it is nil during the import, during cabi_realloc and between calls.
	work *laze.Work
	// out is the arena of the import's result, copied that of a copy of it, and arenas those of its
	// arguments in the guest's memory.
	out, copied laze.Arena
	arenas      [maxMemory]laze.Arena
}

// NewHost returns the host's side of guest.
func NewHost(guest Guest) *Host { return &Host{guest: guest} }

// Export returns x, an interface that the guest exports, as an implementation. A call validates each
// argument in memory, and copies it into the guest. Then it validates the result where the guest has it,
// and copies it out. The guest's calls of its imports run in the work of the call.
//
// The caller of Export has compared the guest's func hashes of x's members with x's own (laze spec/abi.md
// Link check).
func (h *Host) Export(x laze.Interface) laze.Implementation { return &export{h, x} }

type export struct {
	h *Host
	x laze.Interface
}

func (e *export) Interface() laze.Interface { return e.x }

// Height returns 1: the calls pass through the instance.
func (e *export) Height() uint32 { return 1 }

func (e *export) Call(ctx context.Context, work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	h := e.h
	if !h.mu.TryLock() {
		return &laze.CallError{Code: "busy"}
	}
	defer h.mu.Unlock()
	if h.broken != "" {
		return failed("the instance is broken: " + h.broken)
	}
	if uint32(len(args)) != e.x.Params(member) {
		return mismatch
	}
	err := h.call(ctx, e.x, work, member, args, out)
	if e := h.ports.close(args); e != nil && h.broken == "" {
		if e.(*laze.CallError).Code != "call_failed" {
			return e
		}
		return h.broke(e)
	}
	return err
}

// held is a region that the guest holds for the host.
type held struct{ ptr, n uint32 }

// call calls the guest's export of member of x, and frees the regions it gave the guest and the
// result's.
func (h *Host) call(ctx context.Context, x laze.Interface, work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	params := &h.params
	// Each argument is checked before the guest holds a buffer.
	var lowered [maxMemory]struct {
		at int
		b  []byte
	}
	memory := work.Memory
	n, k := 0, 0
	for j, a := range args {
		t := x.ParamType(member, uint32(j))
		switch t.ArgKind() {
		case laze.ArgScalar:
			if a.Kind != laze.ArgScalar {
				return mismatch
			}
			if err := t.CheckScalar(a.Bits); err != nil {
				return err
			}
			params[n] = core(t, a.Bits)
			n++
		case laze.ArgSink, laze.ArgValues, laze.ArgSource:
			fd, err := h.ports.open(t, a)
			if err != nil {
				return err
			}
			params[n] = uint64(fd)
			n++
		default:
			b, err := Lower(t, a, work, &h.copies[k])
			if err != nil {
				return err
			}
			lowered[k].at, lowered[k].b = n, b
			n, k = n+2, k+1
		}
	}
	var given [maxMemory + 1]held
	for i, l := range lowered[:k] {
		size := uint32(len(l.b))
		ptr, err := h.guest.Realloc(ctx, 0, 0, 1, size)
		if err != nil {
			return h.broke(err)
		}
		region, err := regionAt(h.guest.Memory(), ptr, size)
		if err != nil {
			return h.broke(err)
		}
		copy(region, l.b)
		params[l.at], params[l.at+1] = uint64(ptr), uint64(size)
		given[i] = held{ptr, size}
	}
	// The guest has the arguments, so their copies are given back.
	work.Memory = memory
	h.ports.gather(work)
	h.work = work
	r, err := h.guest.Func(ctx, x, member, params[:n])
	h.work = nil
	if err != nil {
		return h.broke(err)
	}
	t, ok := x.MemberType(member)
	switch {
	case !ok:
	case t.ArgKind() == laze.ArgScalar:
		// A refused call's result is not read.
		if h.ports.refused == nil {
			if err := t.PutBits(out, core(t, r)); err != nil {
				return h.broke(err)
			}
		}
	default:
		var b []byte
		if given[k], b, err = pair(h.guest.Memory(), uint32(r)); err != nil {
			return h.broke(err)
		}
		if k++; h.ports.refused == nil {
			if t.ArgKind() != laze.ArgText && t.ArgKind() != laze.ArgBytes {
				// The bytes are those of an arena, or too few for one, which Validate fails.
				h.copied = laze.Arena(arena.Over(nil))
				if len(b) >= laze.Reserved {
					h.copied = laze.MakeArena(b, uint32(len(b)))
				}
				_, err = laze.Validate(work, laze.Value{Type: t, View: laze.View{Arena: &h.copied, Offset: laze.Reserved}})
			}
			switch err {
			case nil:
				err = Lift(t, b, out)
			case laze.ErrTooLarge:
				err = errTooLarge
			default:
				return h.broke(errors.New("the result is not valid: " + err.Error()))
			}
		}
	}
	for _, g := range given[:k] {
		if _, e := h.guest.Realloc(ctx, g.ptr, g.n, 1, 0); e != nil {
			return h.broke(e)
		}
	}
	if err != nil {
		if e := err.(*laze.CallError); e.Code == "call_failed" {
			return h.broke(e)
		}
	}
	return err
}

// broke breaks the instance because of err, and returns the error of the call.
func (h *Host) broke(err error) error {
	if e, ok := err.(*laze.CallError); ok && e.Code == "call_failed" {
		h.broken = e.Message
	} else {
		h.broken = err.Error()
	}
	return failed(h.broken)
}

// Serve serves the guest's call of its import of member of impl's interface. params are its core
// params, with the address of the pair last for a result in memory, and Serve returns its core
// result, or 0 for none. An error is a trap: the runtime unwinds the guest with it.
//
// It reads each argument in memory in the guest's memory, runs impl, and copies a result in memory
// into a buffer of the guest. impl runs in the work of the call of the export that the guest is in, and if
// that has no room, the call of the export fails too_large. Outside such a call, as in cabi_realloc or
// _initialize, an import fails busy. After the call is refused, an import runs nothing: it gives 0, and
// writes no pair.
func (h *Host) Serve(ctx context.Context, impl laze.Implementation, member uint32, params []uint64) (uint64, error) {
	work := h.work
	if work == nil {
		return 0, &laze.CallError{Code: "busy"}
	}
	if h.ports.refused != nil {
		return 0, nil
	}
	h.work = nil
	defer func() { h.work = work }()
	r, err := h.serve(ctx, impl, work, member, params)
	switch {
	case h.ports.refused != nil:
		return 0, nil
	case errors.Is(err, laze.ErrTooLarge):
		h.ports.refused = errTooLarge
		return 0, nil
	}
	return r, err
}

// serve is Serve in work.
func (h *Host) serve(ctx context.Context, impl laze.Implementation, work *laze.Work, member uint32, params []uint64) (uint64, error) {
	x := impl.Interface()
	mem := h.guest.Memory()
	n := x.Params(member)
	var args [maxParams]laze.Arg
	i, k := 0, 0
	for j := range n {
		t := x.ParamType(member, j)
		var err error
		switch t.ArgKind() {
		case laze.ArgScalar:
			args[j] = laze.Arg{Kind: laze.ArgScalar, Bits: core(t, params[i])}
			i++
			continue
		case laze.ArgSink, laze.ArgValues, laze.ArgSource:
			if args[j], err = h.ports.arg(t, uint32(params[i])); err != nil {
				return 0, err
			}
			i++
			continue
		}
		b, err := regionAt(mem, uint32(params[i]), uint32(params[i+1]))
		if err != nil {
			return 0, err
		}
		if args[j], err = Arg(t, b, &h.arenas[k]); err != nil {
			return 0, err
		}
		i, k = i+2, k+1
	}
	memory := work.Memory
	defer work.Return(work.Lend(memory, work.Limits))
	var out laze.View
	t, ok := x.MemberType(member)
	if ok {
		// A result in memory gets half of the work, and the code of the import the rest.
		size := len(memory) / 2
		if t.ArgKind() == laze.ArgScalar {
			size = min(size, laze.Reserved+8)
		}
		h.out = laze.Arena(arena.Over(memory[:size]))
		var err error
		if out, err = t.New(&h.out); err != nil {
			return 0, err
		}
		work.Memory = memory[size:]
	}
	err := laze.Call(ctx, impl, work, member, args[:n], out)
	switch {
	case err != nil || h.ports.refused != nil:
		return 0, err
	case !ok:
		return 0, nil
	case t.ArgKind() == laze.ArgScalar:
		return core(t, t.Bits(out)), nil
	}
	b, err := LowerResult(t, out, work, &h.copied)
	if err != nil {
		return 0, err
	}
	size := uint32(len(b))
	ptr, err := h.guest.Realloc(ctx, 0, 0, 1, size)
	if err != nil {
		return 0, err
	}
	mem = h.guest.Memory()
	region, err := regionAt(mem, ptr, size)
	if err != nil {
		return 0, err
	}
	copy(region, b)
	to, err := regionAt(mem, uint32(params[i]), 8)
	if err != nil {
		return 0, err
	}
	binary.LittleEndian.PutUint32(to, ptr)
	binary.LittleEndian.PutUint32(to[4:], size)
	return 0, nil
}

// core returns the core value of a scalar of type t whose bits, as laze.Arg.Bits holds them, are bits.
// An i32 or an f32 is in the low 32 bits, and an integer narrower than that is extended to it (laze
// spec/abi.md Signature). A Guest's core value may have anything in the bits above, which this clears.
func core(t laze.Type, bits uint64) uint64 {
	switch t.Kind() {
	case "s8":
		bits = uint64(int8(bits))
	case "u8":
		bits = uint64(uint8(bits))
	case "s16":
		bits = uint64(int16(bits))
	case "u16":
		bits = uint64(uint16(bits))
	case "s64", "u64", "f64":
		return bits
	}
	return uint64(uint32(bits))
}
