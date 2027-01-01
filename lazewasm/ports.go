package lazewasm

import (
	"encoding/binary"
	"io"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/abi"
	"laze.build/laze/internal/arena"
)

// FirstPort is the fd of the first sink or source of a call. The next have the fds after it, in the
// order of the params, above every fd of the runtime's own WASI.
const FirstPort = 1 << 30

// The errnos of WASI that a write or a read gives.
const (
	errnoBadFd = 8
	errnoInval = 28
	errnoIO    = 29
)

// port is what an fd leads to: a sink or a source of the call, which is nil for an fd that is not open. The port of
// a sink of values is the writer that gathers each value.
type port struct {
	h      *Host
	stream any
	of     laze.Type // of what it carries
	// The guest wrote have bytes of the next value, which starts with head, its length n. Once that is known, the
	// value is on the stack of the arena, at at.
	have, n, at uint32
	head        [4]byte
}

var closed port

// port returns the port of fd.
func (h *Host) port(fd uint32) *port {
	if i := fd - FirstPort; i < h.open {
		return &h.ports[i]
	}
	return &closed
}

// FdWrite serves the guest's fd_write of fd, which is FirstPort or more, as ServeWrite does. The highest fd takes the
// guest's own error, for want of room or steps, which fails the call and doesn't break the guest.
func (h *Host) FdWrite(mem []byte, fd, iovs, n, written uint32) (uint32, error) {
	p := h.port(fd)
	var w io.Writer
	switch s := p.stream.(type) {
	case io.Writer:
		w = s
	case laze.Values:
		w = p
	default:
		if fd != abi.ErrorFd || !h.running {
			return errnoBadFd, nil
		}
	}
	c := h.a.Call()
	if c.Err != nil {
		return errnoIO, nil
	}
	if fd == abi.ErrorFd {
		return 0, h.guestError(mem, iovs, n, written)
	}
	errno, err := ServeWrite(w, mem, iovs, n, written)
	if c.Err != nil && !c.Refused && !spent(c.Err) {
		return 0, c.Err // what the guest wrote is not a value
	}
	return errno, err
}

// guestError takes the error of a guest that has no room, or too few steps, for what its func does. The call fails with
// it, and the guest is not broken. Any other write is an error, which is a trap.
func (h *Host) guestError(mem []byte, iovs, n, written uint32) error {
	r, b, err := pair(mem, iovs)
	if err != nil {
		return err
	}
	for _, e := range []error{laze.ErrTooLarge, laze.ErrCostLimit} {
		if n == 1 && string(b) == e.Error() {
			h.a.Call().Err = e
			return putTotal(mem, written, r.n)
		}
	}
	return abi.Failed("an error that is not too_large or cost_limit")
}

// FdRead serves the guest's fd_read of fd, which is FirstPort or more, as ServeRead does.
func (h *Host) FdRead(mem []byte, fd, iovs, n, read uint32) (uint32, error) {
	r, ok := h.port(fd).stream.(io.Reader)
	if !ok {
		return errnoBadFd, nil
	}
	if h.a.Call().Err != nil {
		return errnoIO, nil
	}
	return ServeRead(r, mem, iovs, n, read)
}

// Write takes the next bytes that the guest writes to a sink of values. Each value is an arena whose first 4 bytes
// hold its length, and a write may end inside one. The call pays for the copy of each arena, a step for each 8 bytes.
func (p *port) Write(b []byte) (int, error) {
	a := p.h.a
	c := a.Call()
	for rest := b; len(rest) > 0; {
		to := p.head[:]
		if p.have >= 4 {
			to = a.Buf()[p.at:][:p.n]
		}
		k := copy(to[p.have:], rest)
		p.have, rest = p.have+uint32(k), rest[k:]
		switch {
		case int(p.have) < len(to):
		case p.have == 4:
			if p.n = binary.LittleEndian.Uint32(to); p.n < laze.Reserved || p.n >= abi.MaxLen {
				c.Err = abi.Failed("a value of " + strconv.FormatUint(uint64(p.n), 10) + " bytes")
				return 0, c.Err
			}
			// The copy out of the guest is paid before it has room, so the steps bound what a length makes the host do.
			if !a.PayBytes(uint64(p.n)) {
				c.Err = laze.ErrCostLimit
				return 0, c.Err
			}
			var ok bool
			if p.at, ok = a.Push(p.n, 1); !ok {
				c.Err = laze.ErrTooLarge
				return 0, c.Err
			}
		default:
			p.h.value = laze.Arena(*arena.Open(to))
			x, err := abi.Root(p.of, &p.h.value)
			if err != nil {
				c.Err = abi.Failed("a value that is not valid: " + err.Error())
				return 0, c.Err
			}
			if err := p.stream.(laze.Values).Put(x); err != nil {
				return 0, err
			}
			p.drop()
		}
	}
	return len(b), nil
}

// drop drops the value of p. The values that other ports began after it move up.
func (p *port) drop() {
	a := p.h.a
	end := a.End()
	copy(a.Buf()[end+p.n:], a.Buf()[end:p.at])
	a.SetEnd(end + p.n)
	for i := range p.h.ports {
		if x := &p.h.ports[i]; x.at < p.at {
			x.at += p.n
		}
	}
	p.have = 0
}

// ServeWrite serves a guest's fd_write to w. iovs, n and written are its params, and mem is the guest's memory. It
// returns its errno, which is EINVAL for more bytes than mem has, and EIO if w fails. An error is a trap: the
// params lead out of mem.
func ServeWrite(w io.Writer, mem []byte, iovs, n, written uint32) (uint32, error) {
	pairs, err := regionAt(mem, iovs, 8*uint64(n))
	if err != nil {
		return 0, err
	}
	total := uint64(0)
	for k := 4; k < len(pairs); k += 8 {
		total += uint64(binary.LittleEndian.Uint32(pairs[k:]))
	}
	if total > uint64(len(mem)) {
		return errnoInval, nil
	}
	for k := range n {
		_, b, err := pair(mem, iovs+8*k)
		if err != nil {
			return 0, err
		}
		if _, err := w.Write(b); err != nil {
			return errnoIO, nil
		}
	}
	return 0, putTotal(mem, written, uint32(total))
}

// ServeRead serves a guest's fd_read of r, as ServeWrite serves an fd_write. It fills one buffer, and gives no bytes
// only at the end of r.
func ServeRead(r io.Reader, mem []byte, iovs, n, read uint32) (uint32, error) {
	if _, err := regionAt(mem, iovs, 8*uint64(n)); err != nil {
		return 0, err
	}
	for k := range n {
		_, b, err := pair(mem, iovs+8*k)
		if err != nil {
			return 0, err
		}
		if len(b) > 0 {
			got, err := arena.ReadSome(r, b)
			if got == 0 && err != io.EOF {
				return errnoIO, nil
			}
			return 0, putTotal(mem, read, uint32(got))
		}
	}
	return 0, putTotal(mem, read, 0)
}

// putTotal writes n, the bytes that a write or a read moved, at addr of mem.
func putTotal(mem []byte, addr, n uint32) error {
	b, err := regionAt(mem, addr, 4)
	if err == nil {
		binary.LittleEndian.PutUint32(b, n)
	}
	return err
}

// region is where bytes are in the guest's memory.
type region struct{ ptr, n uint32 }

// regionAt returns the n bytes at ptr of a memory mem, without room to append to them in it. It fails
// call_failed if they are not all in it, or are abi.MaxLen or more. Their end may pass 2^32.
func regionAt(mem []byte, ptr uint32, n uint64) ([]byte, error) {
	if n >= abi.MaxLen {
		return nil, abi.Failed("a region of " + strconv.FormatUint(n, 10) + " bytes, 2^28 or more")
	}
	if uint64(ptr)+n > uint64(len(mem)) {
		return nil, abi.Failed("a region at " + strconv.FormatUint(uint64(ptr), 10) + " past the end of memory")
	}
	return mem[ptr:][:n:n], nil
}

// pair returns the region that the pair at addr of mem points to, and its bytes, as regionAt does.
func pair(mem []byte, addr uint32) (region, []byte, error) {
	if uint64(addr)+8 > uint64(len(mem)) {
		return region{}, nil, abi.Failed("a pair at " + strconv.FormatUint(uint64(addr), 10) + " past the end of memory")
	}
	p := mem[addr:][:8]
	r := region{binary.LittleEndian.Uint32(p), binary.LittleEndian.Uint32(p[4:])}
	b, err := regionAt(mem, r.ptr, uint64(r.n))
	return r, b, err
}
