package lazewasm

import (
	"encoding/binary"
	"io"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/valid"
)

// FirstPort is the fd of the first sink or source of a call. The next have the fds after it, in the
// order of the params, above every fd of the runtime's own WASI.
const FirstPort = 1 << 30

// The errnos of WASI that fd_write and fd_read give for a port.
const (
	errnoBadFd = 8
	errnoIO    = 29
)

// Ports serves the sinks and sources of a host's call of an export, each as an fd that the guest
// writes with fd_write or reads with fd_read. A host opens the call's ports with Open, runs the
// export, serves the guest's fd_write and fd_read of an fd from FirstPort on with Write and Read,
// and ends the call with Close.
//
// The zero Ports has none open. One serves call after call, and keeps its buffers between them.
type Ports struct {
	open []port
	// refused is the error of the caller's sink or source that refused the call.
	refused *laze.CallError
	// broken is how the guest broke the ABI, once it did.
	broken error
	// work is the work arena that validates the values of sinks, and copied holds the copy of one that an
	// import puts and that is not contained.
	work, copied laze.Arena
}

// port is a sink or a source. arg holds it.
type port struct {
	arg laze.Arg
	// of is the type of an ArgValues's values, and partial is what the guest wrote of the next one.
	of      laze.Type
	partial []byte
	// eof is whether an ArgSource is at its end.
	eof bool
}

// Open opens arg, a sink or a source of type t, and returns its fd.
func (p *Ports) Open(t laze.Type, arg laze.Arg) (uint32, error) {
	if arg.Kind != t.ArgKind() {
		return 0, mismatch
	}
	n := len(p.open)
	if n < cap(p.open) {
		p.open = p.open[:n+1]
	} else {
		p.open = append(p.open, port{})
	}
	p.open[n] = port{arg: arg, of: t.Elem(), partial: p.open[n].partial[:0]}
	return FirstPort + uint32(n), nil
}

// Refused reports whether a sink or a source of the call failed. The host then runs no import of
// the call: it gives 0, and writes no pair.
func (p *Ports) Refused() bool { return p.refused != nil }

// Close closes the ports of a call whose export returned. It fails call_failed if the guest broke
// the ABI, which breaks the instance, and refused, with the error of the sink or the source, if one
// failed.
func (p *Ports) Close() error {
	err, refused := p.broken, p.refused
	for i := range p.open {
		if len(p.open[i].partial) > 0 && refused == nil && err == nil {
			err = failed("a sink of values ends inside a value")
		}
		p.open[i].arg, p.open[i].partial = laze.Arg{}, p.open[i].partial[:0]
	}
	p.open, p.refused, p.broken = p.open[:0], nil, nil
	switch {
	case err != nil:
		return err
	case refused != nil:
		return refused
	}
	return nil
}

// Arg returns the sink or the source of type t that the guest passes to an import, whose fd is fd.
// It is one of the call's own.
func (p *Ports) Arg(t laze.Type, fd uint32) (laze.Arg, error) {
	i := fd - FirstPort
	if i >= uint32(len(p.open)) {
		return laze.Arg{}, failed("an fd that the host did not open for the call")
	}
	x := &p.open[i]
	if x.arg.Kind != t.ArgKind() {
		return laze.Arg{}, failed("an fd of another kind")
	}
	if len(x.partial) > 0 {
		return laze.Arg{}, failed("a sink of values passed inside a value")
	}
	arg := laze.Arg{Kind: x.arg.Kind}
	switch arg.Kind {
	case laze.ArgSink:
		arg.Sink = portWriter{p, i}
	case laze.ArgSource:
		arg.Source = portReader{p, i}
	default:
		arg.Values = portValues{p, i}
	}
	return arg, nil
}

// fail records err, the error of a caller's sink or source, and returns the refusal it is, or nil.
func (p *Ports) fail(err error) error {
	if err == nil {
		return nil
	}
	if p.refused == nil {
		p.refused = &laze.CallError{Code: "refused", Err: err}
	}
	return p.refused
}

// portWriter, portReader and portValues are port i of p for the code of an import.
type (
	portWriter struct {
		p *Ports
		i uint32
	}
	portReader struct {
		p *Ports
		i uint32
	}
	portValues struct {
		p *Ports
		i uint32
	}
)

// Put gives the caller's sink v as a contained value, as it gets one that the guest writes. Only the guest
// says that the sink takes values of v's type, so v is first validated as a value of the sink's.
func (w portValues) Put(v laze.View) error {
	p, x := w.p, &w.p.open[w.i]
	if p.refused != nil {
		return p.refused
	}
	a, err := valid.Contained(x.of.Linked, x.of.Index, uint8(laze.ArgValue), (*arena.Arena)(v.Arena), v.Offset, 0,
		(*arena.Arena)(&p.work), (*arena.Arena)(&p.copied))
	if err != nil {
		p.broken = err
		return err
	}
	return p.fail(x.arg.Values.Put(laze.View{Arena: (*laze.Arena)(a), Offset: laze.Reserved}))
}

func (w portWriter) Write(b []byte) (int, error) {
	if err := w.p.write(&w.p.open[w.i], b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (r portReader) Read(b []byte) (int, error) {
	n, err := r.p.read(&r.p.open[r.i], b)
	if n == 0 && len(b) > 0 && err == nil {
		return 0, io.EOF
	}
	return n, err
}

// write writes b to the ArgSink of x.
func (p *Ports) write(x *port, b []byte) error {
	if p.refused != nil {
		return p.refused
	}
	n, err := x.arg.Sink.Write(b)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	return p.fail(err)
}

// maxEmptyReads is how many times in a row a source may give no bytes and no error.
const maxEmptyReads = 100

// read reads at least one byte of the ArgSource of x into b, or none at its end.
func (p *Ports) read(x *port, b []byte) (int, error) {
	if p.refused != nil {
		return 0, p.refused
	}
	if len(b) == 0 || x.eof {
		return 0, nil
	}
	for range maxEmptyReads {
		n, err := x.arg.Source.Read(b)
		if err == io.EOF {
			x.eof, err = true, nil
			return n, nil
		}
		if err != nil || n > 0 {
			return n, p.fail(err)
		}
	}
	return 0, p.fail(io.ErrNoProgress)
}

// values gives the ArgValues of x each whole value of what the guest wrote, whose end is b. Each is
// a contained value whose reserved bytes 0 to 3 hold its length.
func (p *Ports) values(x *port, b []byte) error {
	x.partial = append(x.partial, b...)
	rest := x.partial
	for len(rest) >= 4 {
		n := binary.LittleEndian.Uint32(rest)
		if n < laze.Reserved || n >= MaxLen {
			return failed("a value of " + strconv.FormatUint(uint64(n), 10) + " bytes")
		}
		if uint64(len(rest)) < uint64(n) {
			break
		}
		clear(rest[:4])
		a := laze.MakeArena(rest[:n:n], n)
		v := laze.View{Arena: &a, Offset: laze.Reserved}
		contained, err := valid.IsContained(x.of.Linked, x.of.Index, rest[:n], laze.Reserved, (*arena.Arena)(&p.work))
		if err != nil {
			return failed("a value that is not valid: " + err.Error())
		}
		if !contained {
			return failed("a value that is not contained")
		}
		if err := p.fail(x.arg.Values.Put(v)); err != nil {
			x.partial = x.partial[:0]
			return err
		}
		rest = rest[n:]
	}
	x.partial = x.partial[:copy(x.partial, rest)]
	return nil
}

// Write serves the guest's fd_write of fd, which is FirstPort or more, whose params and memory are
// iovs, n, written and mem, and returns its errno. An error is a trap: the params lead out of mem.
func (p *Ports) Write(mem []byte, fd, iovs, n, written uint32) (uint32, error) {
	i := fd - FirstPort
	if i >= uint32(len(p.open)) || p.open[i].arg.Kind == laze.ArgSource {
		return errnoBadFd, nil
	}
	if p.refused != nil || p.broken != nil {
		return errnoIO, nil
	}
	x, total := &p.open[i], uint32(0)
	for k := range n {
		b, err := Pair(mem, iovs+8*k)
		if err != nil {
			return 0, err
		}
		if len(b) == 0 {
			continue
		}
		if x.arg.Kind == laze.ArgSink {
			err = p.write(x, b)
		} else if err = p.values(x, b); err != nil && p.refused == nil {
			p.broken = err
		}
		if err != nil {
			return errnoIO, nil
		}
		total += uint32(len(b))
	}
	return 0, PutTotal(mem, written, total)
}

// Read serves the guest's fd_read of fd as Write serves fd_write. It fills one buffer, so that it
// reads the source once.
func (p *Ports) Read(mem []byte, fd, iovs, n, read uint32) (uint32, error) {
	i := fd - FirstPort
	if i >= uint32(len(p.open)) || p.open[i].arg.Kind != laze.ArgSource {
		return errnoBadFd, nil
	}
	if p.refused != nil || p.broken != nil {
		return errnoIO, nil
	}
	total := 0
	for k := range n {
		b, err := Pair(mem, iovs+8*k)
		if err != nil {
			return 0, err
		}
		if len(b) == 0 {
			continue
		}
		if total, err = p.read(&p.open[i], b); err != nil {
			return errnoIO, nil
		}
		break
	}
	return 0, PutTotal(mem, read, uint32(total))
}

// PutTotal writes n, the bytes that a write or a read moved, at addr of mem.
func PutTotal(mem []byte, addr, n uint32) error {
	b, err := Region(mem, addr, 4)
	if err == nil {
		binary.LittleEndian.PutUint32(b, n)
	}
	return err
}
