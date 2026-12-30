package lazeguest

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"slices"
	"syscall"

	"laze.build/laze"
	"laze.build/laze/lazewasm"
)

// MaxBuffers is the most regions that the guest holds for its host at once: the buffers that
// Realloc made and the results of Export, until the host frees each.
const MaxBuffers = 64

// maxParams is the most core params of a func, with the address of a result's pair, and maxMemory
// the most of its params that are in memory.
const (
	maxParams = 17
	maxMemory = 8
)

// held is a region that the guest holds for its host: its address, its length, and the bytes that
// it is a part of, which keep it from the garbage collector.
type held struct {
	at, n uint32
	b     []byte
}

// state is what the guest holds between the host's calls, which come one at a time.
var state struct {
	held [MaxBuffers]held
	// ports are the sinks and sources of the export in progress.
	ports [maxParams]port
	// refused is whether the host refused a write or a read of the export in progress.
	refused bool
	// copies are the arenas into which an Import copies arguments that are not contained.
	copies [maxMemory]laze.Arena
	// work is the work arena that validates the result of an export.
	work laze.Arena
	// result is where the host writes the pair of the result in memory of an Import's call.
	result [8]byte
}

// addr returns the address of b's bytes in linear memory.
func addr(b []byte) uint32 { return uint32(reflect.ValueOf(b).Pointer()) }

// Realloc is cabi_realloc. Realloc(0, 0, 1, n) returns a zeroed buffer of n bytes, aligned to 1, for
// the host to copy an argument or the result of an import into. The guest holds it until the host
// frees it, or the import's call takes it. Realloc(ptr, n, 1, 0) frees the region at ptr of n bytes
// that the guest holds: a buffer, or the result of an export. It traps on any other arguments, on a
// region the guest does not hold, if n is 2^28 or more, and if the guest holds MaxBuffers already.
func Realloc(old, oldSize, align, newSize uint32) uint32 {
	if align != 1 {
		panic("laze: cabi_realloc of an alignment other than 1")
	}
	if old != 0 && newSize == 0 {
		*find(old, oldSize) = held{}
		return 0
	}
	if old != 0 || oldSize != 0 {
		panic("laze: cabi_realloc only allocates and frees")
	}
	if newSize >= lazewasm.MaxLen {
		panic("laze: cabi_realloc of 2^28 bytes or more")
	}
	// One byte more, so that each buffer has an address of its own.
	b := make([]byte, newSize+1)
	hold(held{addr(b), newSize, b})
	return addr(b)
}

// hold keeps h until the host frees it.
func hold(h held) {
	for i := range state.held {
		if state.held[i].b == nil {
			state.held[i] = h
			return
		}
	}
	panic("laze: more regions held than MaxBuffers")
}

// find returns the region of n bytes that the guest holds at ptr. It traps if there is none.
func find(ptr, n uint32) *held {
	for i := range state.held {
		if h := &state.held[i]; h.b != nil && h.at == ptr {
			if h.n != n {
				panic("laze: a length that is not the region's")
			}
			return h
		}
	}
	panic("laze: no region held at the pointer")
}

// give holds b for the host until it frees the region of n of its bytes from start, and returns the
// address of a pair that points to the region.
func give(b []byte, start, n uint32) uint32 {
	k := len(b)
	b = slices.Grow(b, 8)
	at := addr(b) + start
	b = binary.LittleEndian.AppendUint32(b, at)
	b = binary.LittleEndian.AppendUint32(b, n)
	hold(held{at, n, b})
	return addr(b) + uint32(k)
}

// port is a sink or a source that the host opened for the export in progress: an fd, which the
// guest writes with fd_write and reads with fd_read. It is an io.Writer, an io.Reader and a
// laze.Values.
type port struct {
	fd uint32
	// of is the type of the values of a sink of values, and value the arena of the one it writes.
	of    laze.Type
	value laze.Arena
}

func (p *port) Write(b []byte) (int, error) {
	for n := 0; n < len(b); {
		k, err := syscall.Write(int(p.fd), b[n:])
		if err != nil {
			state.refused = true
			return n, err
		}
		n += k
	}
	return len(b), nil
}

func (p *port) Read(b []byte) (int, error) {
	n, err := syscall.Read(int(p.fd), b)
	switch {
	case err != nil:
		state.refused = true
		return 0, err
	case n == 0 && len(b) > 0:
		return 0, io.EOF
	}
	return n, nil
}

// Put writes v as a contained value whose reserved bytes 0 to 3 hold its length.
func (p *port) Put(v laze.View) error {
	p.value.Reset()
	if _, err := laze.Copy(&p.value, laze.Value{Type: p.of, View: v}); err != nil {
		return err
	}
	b := p.value.Bytes()
	if len(b) >= lazewasm.MaxLen {
		return laze.ErrTooLarge
	}
	binary.LittleEndian.PutUint32(b, uint32(len(b)))
	_, err := p.Write(b)
	clear(b[:4])
	return err
}

// Export runs an export: member of impl, whose core params are raw, each an i32 or f32 in the low
// 32 bits, and an i64 or f64 as its bits. It returns the core result in the same way: a scalar,
// the address of a result's pair, or 0 for none.
//
// Each argument in memory is a region that the guest holds for the host, which the call borrows,
// and the guest holds the result's bytes until the host frees them. If the host refused a sink or a
// source, Export returns 0, or an empty result in memory, which the host does not read. It traps if
// an argument breaks the ABI, if the implementation fails otherwise, if its result is not valid, or
// if its arena of up to 2^28 - 1 bytes had no room.
func Export(impl laze.Implementation, member uint32, raw []uint64) uint64 {
	x := impl.Interface()
	n := x.Params(member)
	var args [maxParams - 1]laze.Arg
	var arenas [maxMemory]laze.Arena
	i, k := 0, 0
	for j := range n {
		t := x.ParamType(member, j)
		kind := t.ArgKind()
		switch kind {
		case laze.ArgScalar:
			args[j] = laze.Arg{Kind: kind, Bits: raw[i]}
			i++
			continue
		case laze.ArgSink, laze.ArgValues, laze.ArgSource:
			p := &state.ports[j]
			p.fd, p.of = uint32(raw[i]), t.Elem()
			args[j] = laze.Arg{Kind: kind}
			switch kind {
			case laze.ArgSink:
				args[j].Sink = p
			case laze.ArgValues:
				args[j].Values = p
			default:
				args[j].Source = p
			}
			i++
			continue
		}
		h := find(uint32(raw[i]), uint32(raw[i+1]))
		start := h.at - addr(h.b)
		a, err := lazewasm.Arg(t, h.b[start:][:h.n:h.n], &arenas[k])
		if err != nil {
			panic("laze: " + err.Error())
		}
		args[j] = a
		i, k = i+2, k+1
	}
	state.refused = false
	out := laze.MakeArena(nil, lazewasm.MaxLen-1)
	call := laze.Call{Out: &out}
	r, err := impl.Call(context.Background(), member, args[:n], &call)
	for j := range state.ports[:n] {
		state.ports[j].fd = 0
	}
	t, ok := x.MemberType(member)
	inMemory := ok && t.ArgKind() != laze.ArgScalar
	switch {
	case state.refused:
		if inMemory {
			return uint64(give(nil, 0, 0))
		}
		return 0
	case errors.Is(err, laze.ErrTooLarge):
		panic("laze: the result's arena had no room")
	case err != nil:
		panic("laze: " + err.Error())
	case !inMemory:
		return r
	}
	b := out.Bytes()
	if kind := t.ArgKind(); kind == laze.ArgText || kind == laze.ArgBytes {
		v := laze.View{Arena: &out, Offset: laze.Reserved}
		return uint64(give(b, v.U32(0), v.U32(4)))
	}
	// The arena may hold more than the result, which is then copied.
	var from, copied laze.Arena
	a, err := lazewasm.Arg(t, b, &from)
	if err == nil {
		b, err = lazewasm.Lower(t, a, &state.work, &copied)
	}
	if err != nil {
		panic("laze: the result: " + err.Error())
	}
	return uint64(give(b, 0, uint32(len(b))))
}

// Import is an interface that the guest imports: a laze.Implementation whose members call the
// wasm imports. Generated code makes one with NewImport.
type Import struct {
	x     laze.Interface
	funcs []func(raw []uint64) uint64
}

// NewImport returns the import of x, whose members call funcs, one for each member in order. Each
// takes the core params of its wasm import as Export takes them, with the address of the pair last
// for a result in memory, and returns the core result.
func NewImport(x laze.Interface, funcs ...func(raw []uint64) uint64) *Import {
	if uint32(len(funcs)) != x.Members() {
		panic("laze: a func for each member")
	}
	return &Import{x, funcs}
}

// Interface returns the interface that the guest imports.
func (m *Import) Interface() laze.Interface { return m.x }

// Height returns 0: the host's code is not counted.
func (m *Import) Height() uint32 { return 0 }

// Call calls the import of member. An argument in memory passes as a pointer into the guest's own
// memory: a value that is not contained is copied first, and validated in call.Out. A sink or a
// source is one that the host opened for the export in progress. A result in memory is the buffer
// that the host made with Realloc, which it copies into call.Out. A host that refused a sink or a
// source of the export runs no import, and the call fails refused.
func (m *Import) Call(_ context.Context, member uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
	if member >= m.x.Members() || uint32(len(args)) != m.x.Params(member) {
		return 0, errArgs
	}
	var raw [maxParams]uint64
	i, k := 0, 0
	for j, a := range args {
		t := m.x.ParamType(member, uint32(j))
		if a.Kind != t.ArgKind() {
			return 0, errArgs
		}
		var to any
		switch a.Kind {
		case laze.ArgScalar:
			raw[i] = a.Bits
			i++
			continue
		case laze.ArgSink:
			to = a.Sink
		case laze.ArgValues:
			to = a.Values
		case laze.ArgSource:
			to = a.Source
		}
		if to != nil {
			p, ok := to.(*port)
			if !ok || p.fd == 0 {
				return 0, &laze.CallError{Code: "call_failed", Message: "a sink or a source that the host did not open for this call"}
			}
			raw[i] = uint64(p.fd)
			i++
			continue
		}
		b, err := lazewasm.Lower(t, a, call.Out, &state.copies[k])
		if err != nil {
			return 0, err
		}
		raw[i], raw[i+1] = uint64(addr(b)), uint64(len(b))
		i, k = i+2, k+1
	}
	t, ok := m.x.MemberType(member)
	inMemory := ok && t.ArgKind() != laze.ArgScalar
	if inMemory {
		clear(state.result[:])
		raw[i] = uint64(addr(state.result[:]))
		i++
	}
	r := m.funcs[member](raw[:i])
	if !inMemory {
		return r, nil
	}
	// The host wrote the pair during the call, through its address, unless it ran no import.
	ptr := binary.LittleEndian.Uint32(state.result[:])
	if ptr == 0 {
		state.refused = true
		return 0, &laze.CallError{Code: "refused"}
	}
	h := find(ptr, binary.LittleEndian.Uint32(state.result[4:]))
	b := h.b[:h.n]
	*h = held{}
	return 0, lazewasm.Lift(t, b, call.Out)
}

// errArgs is the error of arguments that are not those of the member.
var errArgs = &laze.CallError{Code: "call_failed", Message: "the arguments are not those of the member"}

// World is the interfaces of a guest's world, which its link info names. It is the Info of the
// export laze:guest/info#funcs.
type World struct {
	Exports, Imports []laze.Interface
}

// Funcs writes each func of the world, with its func hash: those of the interfaces it exports,
// then those of the interfaces it imports.
func (w *World) Funcs(_ context.Context, a *laze.Arena) (FuncInfoList, error) {
	n := uint32(0)
	for _, x := range slices.Concat(w.Exports, w.Imports) {
		n += x.Members()
	}
	out, err := NewFuncInfoList(a, n)
	if err != nil {
		return FuncInfoList{}, err
	}
	k := uint32(0)
	for i, x := range slices.Concat(w.Exports, w.Imports) {
		for j := range x.Members() {
			name, err := a.NewString(lazewasm.ExportName(x, j))
			if err != nil {
				return FuncInfoList{}, err
			}
			f := out.At(k)
			f.SetName(name)
			f.SetImport(i >= len(w.Exports))
			h := f.Hash()
			for b, v := range x.Hash(j) {
				h.Set(uint32(b), v)
			}
			k++
		}
	}
	return out, nil
}
