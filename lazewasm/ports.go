package lazewasm

import (
	"encoding/binary"
	"io"
	"strconv"

	"laze.build/laze"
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
// The zero Ports has none open. One serves call after call.
type Ports struct {
	open [maxParams]port
	n    uint32 // how many of open are
	// work is that of the call, where values are validated.
	work *laze.Work
	// refused is why the call is refused, once it is: the error of the caller's sink or source, or a value
	// too large for the work.
	refused *laze.CallError
	// broken is how the guest broke the ABI, once it did.
	broken error
}

// port is a sink or a source. arg holds it.
type port struct {
	ports *Ports
	arg   laze.Arg
	// of is the type of an ArgValues's values, partial is what the guest wrote of the next one, and value
	// its arena once it is whole.
	of      laze.Type
	partial []byte
	value   laze.Arena
	// eof is whether an ArgSource is at its end.
	eof bool
}

// Open opens arg, a sink or a source of type t, and returns its fd.
func (p *Ports) Open(t laze.Type, arg laze.Arg) (uint32, error) {
	if arg.Kind != t.ArgKind() || p.n == maxParams {
		return 0, mismatch
	}
	p.open[p.n] = port{ports: p, arg: arg, of: t.Elem()}
	p.n++
	return FirstPort + p.n - 1, nil
}

// gather readies p for a call in work. It takes half of work.Memory for each sink of values, which holds the
// value that the guest writes until it is whole.
func (p *Ports) gather(work *laze.Work) {
	p.work = work
	for i := range p.open[:p.n] {
		if x := &p.open[i]; x.arg.Kind == laze.ArgValues {
			half := len(work.Memory) / 2
			x.partial, work.Memory = work.Memory[:0:half], work.Memory[half:]
		}
	}
}

// Refused reports whether a sink or a source of the call failed. The host then runs no import of
// the call: it gives 0, and writes no pair.
func (p *Ports) Refused() bool { return p.refused != nil }

// Close closes the ports of a call whose export returned, whose arguments were args, and leaves each sink of
// args as the guest did. It fails call_failed if the guest broke the ABI, which breaks the instance,
// refused, with the error of the sink or the source, if one failed, and too_large if the work had no room
// for a value that the guest wrote.
func (p *Ports) Close(args []laze.Arg) error {
	err, refused := p.broken, p.refused
	k := 0
	for j := range args {
		switch args[j].Kind {
		case laze.ArgSink, laze.ArgValues:
			if k < int(p.n) {
				args[j].Sink = p.open[k].arg.Sink
			}
			k++
		case laze.ArgSource:
			k++
		}
	}
	for i := range p.open[:p.n] {
		if len(p.open[i].partial) > 0 && refused == nil && err == nil {
			err = failed("a sink of values ends inside a value")
		}
	}
	clear(p.open[:p.n])
	p.n, p.work, p.refused, p.broken = 0, nil, nil, nil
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
	if i >= p.n {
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
		arg.Sink = laze.MakeSink((*portWriter)(x))
	case laze.ArgSource:
		arg.Source = (*portReader)(x)
	default:
		arg.Sink = laze.Sink{Values: (*portValues)(x)}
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

// portWriter, portReader and portValues are a port for the code of an import.
type (
	portWriter port
	portReader port
	portValues port
)

func (x *portValues) Put(v laze.View) error {
	if x.ports.refused != nil {
		return x.ports.refused
	}
	return x.ports.fail(x.arg.Sink.Put(v))
}

func (x *portWriter) Write(b []byte) (int, error) {
	if err := x.ports.write((*port)(x), b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (x *portReader) Read(b []byte) (int, error) {
	n, err := x.ports.read((*port)(x), b)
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
	_, err := x.arg.Sink.Write(b)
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
	for len(b) > 0 {
		// The length, then the rest of the value.
		n := uint32(4)
		if len(x.partial) >= 4 {
			n = binary.LittleEndian.Uint32(x.partial)
		}
		k := min(int(n)-len(x.partial), len(b), cap(x.partial)-len(x.partial))
		x.partial, b = append(x.partial, b[:k]...), b[k:]
		if len(x.partial) == 4 {
			n = binary.LittleEndian.Uint32(x.partial)
			if n < laze.Reserved || n >= MaxLen {
				return failed("a value of " + strconv.FormatUint(uint64(n), 10) + " bytes")
			}
		}
		if uint64(n) > uint64(cap(x.partial)) {
			p.refused, x.partial = errTooLarge, x.partial[:0]
			return errTooLarge
		}
		if len(x.partial) < int(n) || n == 4 {
			continue
		}
		clear(x.partial[:4])
		x.value = laze.MakeArena(x.partial, n)
		v := laze.View{Arena: &x.value, Offset: laze.Reserved}
		var copied laze.Arena
		a, err := x.of.ContainArg(p.work, laze.Arg{Kind: laze.ArgValue, Value: v}, &copied)
		switch {
		case err == laze.ErrTooLarge:
			p.refused, x.partial = errTooLarge, x.partial[:0]
			return errTooLarge
		case err != nil:
			return failed("a value that is not valid: " + err.Error())
		case a != &x.value:
			return failed("a value that is not contained")
		}
		x.partial = x.partial[:0]
		if err := p.fail(x.arg.Sink.Put(v)); err != nil {
			return err
		}
	}
	return nil
}

// Write serves the guest's fd_write of fd, which is FirstPort or more, whose params and memory are
// iovs, n, written and mem, and returns its errno. An error is a trap: the params lead out of mem.
func (p *Ports) Write(mem []byte, fd, iovs, n, written uint32) (uint32, error) {
	i := fd - FirstPort
	if i >= p.n || p.open[i].arg.Kind == laze.ArgSource {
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
	if i >= p.n || p.open[i].arg.Kind != laze.ArgSource {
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
