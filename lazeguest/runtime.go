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
	"laze.build/laze/internal/arena"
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

// held is a region that the guest holds for its host: its address, its bytes, which are nil if it holds none,
// and where they end in the guest's memory. pair is where the host reads the pair of a result.
type held struct {
	at   uint32
	b    []byte
	end  int
	pair [8]byte
}

// state is what the guest holds between the host's calls, which come one at a time.
var state struct {
	// memory is what Start gave. work is what the implementation of an export works in, whose Memory is
	// what follows the last region held.
	memory []byte
	work   laze.Work
	held   [MaxBuffers]held
	// ports are the sinks and sources of the export in progress, and arenas those of its arguments in
	// memory. result is the arena of its result, and copied that of a copy of it.
	ports          [maxParams]port
	arenas         [maxMemory]laze.Arena
	result, copied laze.Arena
	// running is whether an export is in progress, and refused whether the host refused a write or a read
	// of it.
	running, refused bool
	// copies are the arenas into which an Import copies arguments that are not contained, raw its core
	// params, and pair where the host writes the pair of its result.
	copies [maxMemory]laze.Arena
	raw    [maxParams]uint64
	pair   [8]byte
	// taken is whether the host took a buffer during the import in progress, which is that of its result.
	taken bool
}

// Start gives the guest its memory, which every call of an export runs in: the arguments that the host
// copies in, what the implementation works in, and the result. An export that needs more than memory traps.
// The guest allocates nothing else for a call, but for its link info, which a host reads once. Call Start
// once, from an init func.
func Start(memory []byte) { state.memory, state.work.Memory = memory, memory }

// addr returns the address of b's bytes in linear memory, or 0 if it has none.
func addr(b []byte) uint32 {
	if cap(b) == 0 {
		return 0
	}
	return uint32(reflect.ValueOf(&b[:1][0]).Pointer())
}

// Realloc is cabi_realloc. Realloc(0, 0, 1, n) returns a buffer of n bytes, aligned to 1, for the host to
// copy an argument or the result of an import into. The guest holds it until the host frees it, or the
// import's call takes it. During an import, the host takes one buffer at most, for its result in memory.
// Realloc(ptr, n, 1, 0) frees the region at ptr of n bytes that the guest holds: a buffer, or the result of an
// export. It traps on any other arguments, on a region the guest does not hold, if the memory that Start gave
// has no room, and if the guest holds MaxBuffers already.
func Realloc(old, oldSize, align, newSize uint32) uint32 {
	if align != 1 {
		panic("laze: cabi_realloc of an alignment other than 1")
	}
	if old != 0 && newSize == 0 {
		free(find(old, oldSize))
		return 0
	}
	if old != 0 || oldSize != 0 {
		panic("laze: cabi_realloc only allocates and frees")
	}
	if state.running {
		if state.taken {
			panic("laze: more than one buffer for the result of an import")
		}
		state.taken = true
	}
	memory := state.work.Memory
	// One byte more, so that each buffer has an address of its own.
	if uint64(newSize) >= uint64(len(memory)) {
		panic("laze: the guest's memory has no room for a buffer")
	}
	state.work.Memory = memory[newSize+1:]
	return hold(memory[:newSize:newSize+1], len(state.memory)-len(state.work.Memory)).at
}

// hold keeps b, which ends at end in the guest's memory, until the host frees it.
func hold(b []byte, end int) *held {
	for i := range state.held {
		if h := &state.held[i]; h.b == nil {
			h.at, h.b, h.end = addr(b), b, end
			return h
		}
	}
	panic("laze: more regions held than MaxBuffers")
}

// find returns the region of n bytes that the guest holds at ptr. It traps if there is none.
func find(ptr, n uint32) *held {
	for i := range state.held {
		if h := &state.held[i]; h.b != nil && h.at == ptr {
			if uint32(len(h.b)) != n {
				panic("laze: a length that is not the region's")
			}
			return h
		}
	}
	panic("laze: no region held at the pointer")
}

// free gives up h.
func free(h *held) {
	*h = held{}
	if !state.running {
		release()
	}
}

// release makes all that follows the last region held free, once no export is in progress.
func release() {
	end := 0
	for i := range state.held {
		if h := &state.held[i]; h.b != nil {
			end = max(end, h.end)
		}
	}
	state.work.Memory = state.memory[end:]
}

// give moves b to the start of memory, which is the guest's memory past what it holds, and holds it there
// until the host frees it. It returns the address of a pair that points to it.
func give(memory, b []byte) uint32 {
	n := copy(memory, b)
	h := hold(memory[:n:n], len(state.memory)-len(memory)+n)
	if n == 0 {
		h.b = h.pair[:0]
		h.at = addr(h.b) // an address that is not 0
	}
	binary.LittleEndian.PutUint32(h.pair[:], h.at)
	binary.LittleEndian.PutUint32(h.pair[4:], uint32(n))
	return addr(h.pair[:])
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
	p.value = laze.Arena(arena.Over(state.work.Memory))
	if _, err := laze.Copy(&p.value, laze.Value{Type: p.of, View: v}); err != nil {
		return err
	}
	b := p.value.Bytes()
	if len(b) >= lazewasm.MaxLen {
		return laze.ErrTooLarge
	}
	binary.LittleEndian.PutUint32(b, uint32(len(b)))
	_, err := p.Write(b)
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
// if the memory that Start gave has no room.
//
// The result gets half of the memory that the arguments leave, and the implementation the rest.
func Export(impl laze.Implementation, member uint32, raw []uint64) uint64 {
	x := impl.Interface()
	n := x.Params(member)
	var args [maxParams - 1]laze.Arg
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
				args[j].Sink = laze.MakeSink(p)
			case laze.ArgValues:
				args[j].Sink = laze.Sink{Values: p}
			default:
				args[j].Source = p
			}
			i++
			continue
		}
		h := find(uint32(raw[i]), uint32(raw[i+1]))
		a, err := lazewasm.Arg(t, h.b, &state.arenas[k])
		if err != nil {
			panic("laze: " + err.Error())
		}
		args[j] = a
		i, k = i+2, k+1
	}
	state.refused = false
	var out laze.View
	t, ok := x.MemberType(member)
	inMemory := ok && t.ArgKind() != laze.ArgScalar
	defer release()
	memory := state.work.Memory
	if ok {
		size := len(memory) / 2
		if !inMemory {
			size = min(size, laze.Reserved+8)
		}
		state.result = laze.Arena(arena.Over(memory[:size]))
		state.work.Memory = memory[size:]
		var err error
		if out, err = t.New(&state.result); err != nil {
			panic("laze: " + err.Error())
		}
	}
	state.running = true
	err := laze.Call(context.Background(), impl, &state.work, member, args[:n], out)
	state.running = false
	for j := range state.ports[:n] {
		state.ports[j].fd = 0
	}
	switch {
	case state.refused:
		if inMemory {
			return uint64(give(memory, nil))
		}
		return 0
	case errors.Is(err, laze.ErrTooLarge):
		panic("laze: the guest's memory had no room")
	case err != nil:
		panic("laze: " + err.Error())
	case !ok:
		return 0
	case !inMemory:
		return t.Bits(out)
	}
	// The implementation may leave more in out's arena than its result, which the host must not get.
	b, err := lazewasm.LowerResult(t, out, &state.work, &state.copied)
	if err != nil {
		panic("laze: " + err.Error())
	}
	return uint64(give(memory, b))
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
// memory: a value that is not contained is copied first. A sink or a source is one that the host opened
// for the export in progress. A result in memory is the buffer that the host made with Realloc,
// which it moves to out. A host that refused a sink or a source of the export runs no import, and the
// call fails refused.
func (m *Import) Call(_ context.Context, work *laze.Work, member uint32, args []laze.Arg, out laze.View) error {
	if member >= m.x.Members() || uint32(len(args)) != m.x.Params(member) {
		return errArgs
	}
	if state.refused {
		return errRefused
	}
	raw := &state.raw
	i, k := 0, 0
	for j, arg := range args {
		t := m.x.ParamType(member, uint32(j))
		if arg.Kind != t.ArgKind() {
			return errArgs
		}
		var p *port
		switch arg.Kind {
		case laze.ArgScalar:
			raw[i] = lazewasm.Core(t, arg.Bits)
			i++
			continue
		case laze.ArgSink, laze.ArgValues:
			p = portOf(&arg.Sink)
		case laze.ArgSource:
			p, _ = arg.Source.(*port)
		}
		if arg.Kind >= laze.ArgSink {
			if p == nil || p.fd == 0 {
				return &laze.CallError{Code: "call_failed", Message: "a sink or a source that the host did not open for this call"}
			}
			raw[i] = uint64(p.fd)
			i++
			continue
		}
		b, err := lazewasm.Lower(t, arg, work, &state.copies[k])
		if err != nil {
			return err
		}
		raw[i], raw[i+1] = uint64(addr(b)), uint64(len(b))
		i, k = i+2, k+1
	}
	t, ok := m.x.MemberType(member)
	inMemory := ok && t.ArgKind() != laze.ArgScalar
	if inMemory {
		clear(state.pair[:])
		raw[i] = uint64(addr(state.pair[:]))
		i++
	}
	state.taken = false
	r := m.funcs[member](raw[:i])
	if state.taken && !inMemory {
		panic("laze: a buffer for an import without a result in memory")
	}
	switch {
	case !ok:
		return nil
	case !inMemory:
		return t.PutBits(out, r)
	}
	// The host wrote the pair during the call, through its address, unless it ran no import.
	ptr := binary.LittleEndian.Uint32(state.pair[:])
	if ptr == 0 {
		state.refused = true
		return errRefused
	}
	h := find(ptr, binary.LittleEndian.Uint32(state.pair[4:]))
	b := h.b
	free(h)
	return lazewasm.Lift(t, b, out)
}

// portOf returns the port that s writes to, also through the sinks of the code of an export, or nil.
func portOf(s *laze.Sink) *port {
	for {
		var to any = s.Writer
		if s.Values != nil {
			to = s.Values
		}
		switch to := to.(type) {
		case *port:
			return to
		case *laze.Sink:
			s = to
		default:
			return nil
		}
	}
}

var (
	errArgs    = &laze.CallError{Code: "call_failed", Message: "the arguments are not those of the member"}
	errRefused = &laze.CallError{Code: "refused"}
)

// World is the interfaces of a guest's world, which its link info names. It is the Info of the
// export laze:guest/info#funcs.
type World struct {
	Exports, Imports []laze.Interface
}

// Funcs writes each func of the world, with its func hash: those of the interfaces it exports,
// then those of the interfaces it imports.
func (w *World) Funcs(_ context.Context, _ *laze.Work, out FuncInfoListBox) error {
	n := uint32(0)
	for _, x := range slices.Concat(w.Exports, w.Imports) {
		n += x.Members()
	}
	a := out.VIEW.Arena
	list, err := NewFuncInfoList(a, n)
	if err != nil {
		return err
	}
	k := uint32(0)
	for i, x := range slices.Concat(w.Exports, w.Imports) {
		for j := range x.Members() {
			name, err := a.NewString(lazewasm.ExportName(x, j))
			if err != nil {
				return err
			}
			f := list.At(k)
			f.SetName(name)
			f.SetImport(i >= len(w.Exports))
			h := f.Hash()
			for b, v := range x.Hash(j) {
				h.Set(uint32(b), v)
			}
			k++
		}
	}
	out.Set(list)
	return nil
}
