package lazeguest

import (
	"context"
	"encoding/binary"
	"io"
	"reflect"
	"slices"
	"syscall"

	"laze.build/laze"
	"laze.build/laze/internal/abi"
	"laze.build/laze/internal/arena"
	"laze.build/laze/lazewasm"
)

// MaxBuffers is the most regions that the guest holds for its host at once: the buffers that
// Realloc made and the results of Export, until the host frees each.
const MaxBuffers = 64

// held is a region that the guest holds for its host. Its address is at, which is 0 if it holds none, and end is where
// the region ends in the guest's memory. pair is where the host reads the pair of a result.
type held struct {
	at   uint32
	b    []byte
	end  uint32
	pair [8]byte
}

// state is what the guest holds between the host's calls, which come one at a time.
var state struct {
	// memory is what Start gave. The regions held are in it, and after them is the arena of an export, a.
	memory []byte
	steps  uint64
	held   [MaxBuffers]held
	a      laze.Arena
	// ports are the sinks and sources of the export in progress, and args the arenas of its arguments in
	// memory. refused is whether the host refused a write, a read or an import of it.
	ports   [laze.MaxParams]port
	args    [abi.MaxMemory]laze.Arena
	refused bool
	// importing is the arena that an import runs in, or nil. raw are its core params, and pair is where the host
	// writes the pair of its result, whose bytes are buffer, on the arena's stack.
	importing *arena.Arena
	raw       [abi.MaxParams]uint64
	pair      [8]byte
	buffer    []byte
}

// Start gives the guest its memory, which every call of an export runs in: the arguments that the host
// copies in, what the implementation works in, and the result. An export that needs more than memory traps,
// and so does one that takes more than steps, as laze.Arena counts them. The guest allocates nothing else for
// a call, but for its link info, which a host reads once. Call Start once, from an init func.
func Start(memory []byte, steps uint64) { state.memory, state.steps = memory, steps }

// addr returns the address of b's bytes in linear memory, or 0 if it has none.
func addr(b []byte) uint32 {
	if cap(b) == 0 {
		return 0
	}
	return uint32(reflect.ValueOf(&b[:1][0]).Pointer())
}

// Realloc is cabi_realloc. Realloc(0, 0, 1, n) returns a buffer of n bytes, aligned to 1, for the host to
// copy an argument or the result of an import into. It returns 0 if there is no room for it in the memory that Start
// gave, or if the guest holds MaxBuffers already. The guest holds the buffer until the host frees it, or the
// import's call takes it. Realloc(ptr, n, 1, 0) frees the region at ptr of n bytes that the guest holds: a buffer,
// or the result of an export. It traps on any other arguments, and on a region the guest does not hold.
func Realloc(old, oldSize, align, newSize uint32) uint32 {
	switch {
	case align != 1:
		panic("laze: cabi_realloc of an alignment other than 1")
	case old != 0 && newSize == 0:
		*find(old, oldSize) = held{}
		return 0
	case old != 0 || oldSize != 0:
		panic("laze: cabi_realloc only allocates and frees")
	case state.importing == nil:
		h := hold(used(), newSize)
		if h == nil {
			return 0
		}
		return h.at
	}
	at, ok := state.importing.Push(newSize, 1)
	if !ok {
		return 0
	}
	state.buffer = place(state.importing.Buf()[at:][:newSize:newSize], &state.pair)
	return addr(state.buffer)
}

// used returns where the regions held end in the guest's memory.
func used() uint32 {
	end := uint32(0)
	for i := range state.held {
		end = max(end, state.held[i].end)
	}
	return end
}

// place returns b, or if it is empty, no bytes at pair, so that they have an address.
func place(b []byte, pair *[8]byte) []byte {
	if len(b) == 0 {
		return pair[:0]
	}
	return b
}

// hold holds the n bytes at start in the guest's memory until the host frees them. It returns nil if they are not all
// in it, or if the guest holds MaxBuffers already.
func hold(start, n uint32) *held {
	if uint64(start)+uint64(n) > uint64(len(state.memory)) {
		return nil
	}
	for i := range state.held {
		if h := &state.held[i]; h.at == 0 {
			h.b, h.end = place(state.memory[start:][:n:n], &h.pair), start+n
			h.at = addr(h.b)
			return h
		}
	}
	return nil
}

// find returns the region of n bytes that the guest holds at ptr. It traps if there is none.
func find(ptr, n uint32) *held {
	for i := range state.held {
		if h := &state.held[i]; ptr != 0 && h.at == ptr {
			if uint32(len(h.b)) != n {
				panic("laze: a length that is not the region's")
			}
			return h
		}
	}
	panic("laze: no region held at the pointer")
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

// Put writes an arena that holds a copy of v and nothing else, whose first 4 bytes hold its length.
func (p *port) Put(v laze.View) error {
	p.value = laze.Arena(arena.Make((*arena.Arena)(&state.a).Free(), 0))
	to, err := p.of.New(&p.value)
	if err == nil {
		err = laze.CopyAt(to, laze.Value{Type: p.of, View: v})
	}
	if err != nil {
		return err
	}
	b := p.value.Bytes()
	if len(b) >= abi.MaxLen {
		return laze.ErrTooLarge
	}
	binary.LittleEndian.PutUint32(b, uint32(len(b)))
	_, err = p.Write(b)
	return err
}

// Export runs an export: member of impl, whose core params are raw, each an i32 or f32 in the low
// 32 bits, and an i64 or f64 as its bits. It returns the core result in the same way: a scalar,
// the address of a result's pair, or 0 for none.
//
// Each argument in memory is a region that the guest holds for the host, which the call borrows. impl runs in an
// arena over the rest of the memory that Start gave. The guest holds that arena, with the result and all that impl
// left there, until the host frees it. If the host refused a sink, a source or an import, Export returns 0, or an
// empty result in memory, which the host does not read. It traps if an argument breaks the ABI, if the implementation
// fails otherwise, if its result is not valid, or if the memory has no room.
func Export(impl laze.Implementation, member uint32, raw []uint64) uint64 {
	x := impl.Interface()
	n := x.Params(member)
	var args [laze.MaxParams]laze.Arg
	i, k := 0, 0
	for j := range n {
		t := x.ParamType(member, j)
		switch t.Pass() {
		case laze.PassBits:
			args[j].Bits = raw[i]
			i++
		case laze.PassPlace, laze.PassRange:
			var err error
			h := find(uint32(raw[i]), uint32(raw[i+1]))
			if args[j], err = abi.Arg(t, h.b, &state.args[k]); err != nil {
				panic("laze: " + err.Error())
			}
			i, k = i+2, k+1
		default:
			p := &state.ports[j]
			p.fd, p.of = uint32(raw[i]), t.Elem()
			args[j].Stream = p
			i++
		}
	}
	a, start := (*arena.Arena)(&state.a), used()
	a.Reuse(state.memory[start:], state.steps)
	t, ok := x.MemberType(member)
	inMemory := ok && t.Pass() != laze.PassBits
	// A value crosses at laze.Reserved, so its place there comes first.
	var root laze.View
	if inMemory && !abi.Raw(t) {
		var err error
		if root, err = t.New(&state.a); err != nil {
			panic("laze: " + err.Error())
		}
	}
	rootEnd := a.Len()
	state.refused = false
	bits, err := laze.Call(context.Background(), &state.a, impl, member, args[:n])
	if err != nil && !state.refused {
		panic("laze: " + err.Error())
	}
	if !inMemory {
		return bits
	}
	// What crosses is the whole arena, or the text or the bytes in it.
	at, size := uint32(0), a.Len()
	switch {
	case state.refused:
		size = 0
	case abi.Raw(t):
		if size = uint32(bits >> 32); size > 0 {
			at = uint32(bits)
		}
	case t.Pass() == laze.PassRange:
		root.PutU64(0, bits)
	case t.Kind() == "box":
		root.PutU32(0, uint32(bits))
	default:
		copy(a.Bytes()[laze.Reserved:rootEnd], a.Bytes()[uint32(bits):])
	}
	h := hold(start+at, size)
	if h == nil {
		panic("laze: more regions held than MaxBuffers")
	}
	binary.LittleEndian.PutUint32(h.pair[:], h.at)
	binary.LittleEndian.PutUint32(h.pair[4:], size)
	return uint64(addr(h.pair[:]))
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

// Run calls the import of member. An argument in memory passes as a pointer into the guest's own memory, to a copy if
// it is not text or bytes. A sink or a source has to be one that the host opened for the export in progress, or the
// call fails. A result in memory is in the buffer that the host made with Realloc, from which it is copied to a's
// values. A host that refused a sink, a source or an import of the export runs no import, and the call fails refused.
func (m *Import) Run(_ context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	if state.refused {
		return 0, errRefused
	}
	raw, start := &state.raw, a.Len()
	i := 0
	for j, arg := range args {
		t := m.x.ParamType(member, uint32(j))
		switch t.Pass() {
		case laze.PassBits:
			raw[i] = abi.Core(t, arg.Bits)
			i++
		case laze.PassPlace, laze.PassRange:
			b, err := abi.Lower(t, a, arg)
			if err != nil {
				return 0, err
			}
			raw[i], raw[i+1] = uint64(addr(b)), uint64(len(b))
			i += 2
		default:
			// Each call that the stream was passed through in another arena has one of its own for it.
			s := arg.Stream
			for given, ok := s.(arena.Given); ok; given, ok = s.(arena.Given) {
				s = given.Given()
			}
			p, ok := s.(*port)
			if !ok {
				return 0, abi.Failed("a sink or a source that the host did not open for this call")
			}
			raw[i] = uint64(p.fd)
			i++
		}
	}
	t, ok := m.x.MemberType(member)
	inMemory := ok && t.Pass() != laze.PassBits
	if inMemory {
		clear(state.pair[:])
		raw[i] = uint64(addr(state.pair[:]))
		i++
	}
	state.importing = (*arena.Arena)(a)
	r := m.funcs[member](raw[:i])
	b := state.buffer
	state.importing, state.buffer = nil, nil
	a.Truncate(start)
	switch {
	case !ok:
		return 0, nil
	case !inMemory:
		return r, nil
	}
	// The host wrote the pair during the call, through its address, unless it ran no import.
	ptr, n := binary.LittleEndian.Uint32(state.pair[:]), binary.LittleEndian.Uint32(state.pair[4:])
	if ptr == 0 {
		state.refused = true
		return 0, errRefused
	}
	if ptr != addr(b) || n != uint32(len(b)) {
		panic("laze: a pair that is not of the buffer")
	}
	return abi.Lift(t, a, b)
}

var errRefused = &laze.CallError{Code: "refused"}

// World is the interfaces of a guest's world, which its link info names. It is the Info of the
// export laze:guest/info#funcs.
type World struct {
	Exports, Imports []laze.Interface
}

// Funcs returns each func of the world, with its func hash: those of the interfaces it exports,
// then those of the interfaces it imports.
func (w *World) Funcs(_ context.Context, a *laze.Arena) (FuncInfoList, error) {
	n := uint32(0)
	for _, x := range slices.Concat(w.Exports, w.Imports) {
		n += x.Members()
	}
	list, err := NewFuncInfoList(a, n)
	if err != nil {
		return list, err
	}
	k := uint32(0)
	for i, x := range slices.Concat(w.Exports, w.Imports) {
		for j := range x.Members() {
			name, err := a.NewString(lazewasm.ExportName(x, j))
			if err != nil {
				return list, err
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
	return list, nil
}
