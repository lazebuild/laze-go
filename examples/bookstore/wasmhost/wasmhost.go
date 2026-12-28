// Package wasmhost runs laze guests on wazero. Package lazewasm has the host's side of the call ABI
// (laze spec/abi.md), and this package gives it a guest that wazero runs, with the link checks.
//
// Instantiate runs a guest with an implementation of each interface that it imports, and reads the
// guest's link info. Instance.Export checks the func hashes of an interface that the guest
// exports, and gives it as a laze.Implementation. Calls on one instance run one at a time, and one
// that arrives during another fails busy. An instance that traps or breaks the ABI is broken, and
// every later call fails.
package wasmhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"laze.build/laze"
	"laze.build/laze/lazeguest"
	"laze.build/laze/lazewasm"
)

// Instance is an instance of a guest. Goroutines may share it.
type Instance struct {
	runtime wazero.Runtime
	mod     api.Module
	realloc api.Function
	host    *lazewasm.Host
	// info is the guest's link info: funcs of laze:guest/info.
	info lazeguest.FuncInfoList
	// funcs holds, for each laze.Interface that Export gave, the []api.Function of its members.
	funcs sync.Map
	// stack holds the params and the result of the call of an export, and reallocStack those of
	// cabi_realloc, which the host also calls during an export.
	stack        [17]uint64
	reallocStack [4]uint64
}

// Instantiate instantiates the guest wasmBytes with WASI and imports, the host code of the interfaces
// that it imports, and calls _initialize if the guest exports it. Then it reads the guest's link
// info, and compares the func hash of each import with that of its host code. The guest writes to the
// host's stderr, and has no other file.
//
// It fails missing_interface or missing_func for an import that imports does not serve,
// missing_info for a guest without link info, and incompatible_func for an import whose func hash
// differs.
func Instantiate(ctx context.Context, wasmBytes []byte, imports ...laze.Implementation) (*Instance, error) {
	in := &Instance{runtime: wazero.NewRuntime(ctx)}
	in.host = lazewasm.NewHost(module{in})
	if err := in.instantiate(ctx, wasmBytes, imports); err != nil {
		in.Close(ctx)
		return nil, err
	}
	return in, nil
}

func (in *Instance) instantiate(ctx context.Context, wasmBytes []byte, imports []laze.Implementation) error {
	r := in.runtime
	if err := in.wasi(ctx); err != nil {
		return err
	}
	c, err := r.CompileModule(ctx, wasmBytes)
	if err != nil {
		return err
	}
	if err := checkImports(c, imports); err != nil {
		return err
	}
	for _, impl := range imports {
		x := impl.Interface()
		b := r.NewHostModuleBuilder(lazewasm.ModuleName(x))
		for j := range x.Members() {
			params, results, inMemory := signature(x, j)
			if inMemory {
				params, results = append(params, results...), nil
			}
			serve := func(ctx context.Context, _ api.Module, stack []uint64) {
				bits, err := in.host.Serve(ctx, impl, j, stack[:len(params)])
				if err != nil {
					panic(err)
				}
				if len(results) > 0 {
					stack[0] = bits
				}
			}
			b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(serve), params, results).Export(lazewasm.FieldName(x.MemberName(j)))
		}
		if _, err := b.Instantiate(ctx); err != nil {
			return err
		}
	}
	if in.mod, err = r.InstantiateModule(ctx, c, wazero.NewModuleConfig().WithName("").WithStartFunctions()); err != nil {
		return err
	}
	if in.realloc = in.mod.ExportedFunction("cabi_realloc"); in.realloc == nil {
		return errors.New("the guest exports no cabi_realloc")
	}
	if init := in.mod.ExportedFunction("_initialize"); init != nil {
		if _, err := init.Call(ctx); err != nil {
			return fmt.Errorf("_initialize: %w", err)
		}
	}
	if in.mod.ExportedFunction(lazewasm.ExportName(lazeguest.InterfaceInfo, 0)) == nil {
		return errors.New("missing_info")
	}
	info, err := in.export(lazeguest.InterfaceInfo)
	if err != nil {
		return err
	}
	funcs, err := lazeguest.NewInfo(info)
	if err != nil {
		return err
	}
	out, err := lazeguest.NewFuncInfoListBox(new(laze.Arena))
	if err != nil {
		return err
	}
	if err := funcs.Funcs(ctx, &laze.Work{Memory: make([]byte, 1<<20)}, out); err != nil {
		return err
	}
	in.info = out.Get()
	for _, impl := range imports {
		x := impl.Interface()
		for j := range x.Members() {
			name := lazewasm.ExportName(x, j)
			if f, ok := in.find(name, true); ok && !bytes.Equal(hash(f), x.Hash(j)) {
				return errors.New("incompatible_func: " + name)
			}
		}
	}
	return nil
}

// checkImports checks that imports has each func that c imports, but WASI's.
func checkImports(c wazero.CompiledModule, imports []laze.Implementation) error {
	for _, f := range c.ImportedFunctions() {
		module, name, _ := f.Import()
		if module == wasi_snapshot_preview1.ModuleName {
			continue
		}
		var impl laze.Implementation
		for _, i := range imports {
			if lazewasm.ModuleName(i.Interface()) == module {
				impl = i
			}
		}
		if impl == nil {
			return errors.New("missing_interface: " + module)
		}
		x := impl.Interface()
		found := false
		for j := range x.Members() {
			found = found || lazewasm.FieldName(x.MemberName(j)) == name
		}
		if !found {
			return errors.New("missing_func: " + module + "#" + name)
		}
	}
	return nil
}

// errnoBadFd is WASI's errno of an fd that is not open.
const errnoBadFd = 8

// wasi instantiates WASI, whose fd_write and fd_read serve the sinks and sources of a call. Of the
// others, a write to stdout is dropped, one to stderr is the host's, and stdin is at its end.
func (in *Instance) wasi(ctx context.Context) error {
	b := in.runtime.NewHostModuleBuilder(wasi_snapshot_preview1.ModuleName)
	wasi_snapshot_preview1.NewFunctionExporter().ExportFunctions(b)
	// port is FdWrite or FdRead of the host, and file serves an fd below FirstPort.
	export := func(name string, port, file func(mem []byte, fd, iovs, n, total uint32) (uint32, error)) {
		serve := func(_ context.Context, mod api.Module, stack []uint64) {
			f := file
			if uint32(stack[0]) >= lazewasm.FirstPort {
				f = port
			}
			errno, err := f(memoryOf(mod), uint32(stack[0]), uint32(stack[1]), uint32(stack[2]), uint32(stack[3]))
			if err != nil {
				panic(err)
			}
			stack[0] = uint64(errno)
		}
		i32 := api.ValueTypeI32
		b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(serve), []api.ValueType{i32, i32, i32, i32}, []api.ValueType{i32}).Export(name)
	}
	export("fd_write", in.host.FdWrite, writeFile)
	export("fd_read", in.host.FdRead, readFile)
	_, err := b.Instantiate(ctx)
	return err
}

func writeFile(mem []byte, fd, iovs, n, written uint32) (uint32, error) {
	if fd != 1 && fd != 2 {
		return errnoBadFd, nil
	}
	total := uint32(0)
	for k := range n {
		b, err := lazewasm.Pair(mem, iovs+8*k)
		if err != nil {
			return 0, err
		}
		if fd == 2 {
			os.Stderr.Write(b)
		}
		total += uint32(len(b))
	}
	return 0, lazewasm.PutTotal(mem, written, total)
}

func readFile(mem []byte, fd, _, _, read uint32) (uint32, error) {
	if fd != 0 {
		return errnoBadFd, nil
	}
	return 0, lazewasm.PutTotal(mem, read, 0)
}

// Close closes the instance and its runtime.
func (in *Instance) Close(ctx context.Context) error { return in.runtime.Close(ctx) }

// find returns the entry of the guest's link info named name that the guest imports, or exports.
func (in *Instance) find(name string, imported bool) (lazeguest.FuncInfo, bool) {
	for _, f := range in.info.All() {
		if f.Import() == imported && f.Name().CompareString(name) == 0 {
			return f, true
		}
	}
	return lazeguest.FuncInfo{}, false
}

// hash returns the func hash of f.
func hash(f lazeguest.FuncInfo) []byte {
	h := f.Hash().VIEW
	return h.Arena.Bytes()[h.Offset : h.Offset+32]
}

// Export returns the interface x, which the guest exports, as an implementation. It fails
// missing_func for a member that the guest does not export, and incompatible_func for one whose
// func hash or core signature differs.
func (in *Instance) Export(x laze.Interface) (laze.Implementation, error) {
	for j := range x.Members() {
		name := lazewasm.ExportName(x, j)
		f, ok := in.find(name, false)
		if !ok {
			return nil, errors.New("missing_func: " + name)
		}
		if !bytes.Equal(hash(f), x.Hash(j)) {
			return nil, errors.New("incompatible_func: " + name)
		}
	}
	return in.export(x)
}

// export returns the interface x as Export does, comparing no func hash.
func (in *Instance) export(x laze.Interface) (laze.Implementation, error) {
	funcs := make([]api.Function, x.Members())
	for j := range funcs {
		name := lazewasm.ExportName(x, uint32(j))
		f := in.mod.ExportedFunction(name)
		if f == nil {
			return nil, errors.New("missing_func: " + name)
		}
		params, results, _ := signature(x, uint32(j))
		if d := f.Definition(); !bytes.Equal(d.ParamTypes(), params) || !bytes.Equal(d.ResultTypes(), results) {
			return nil, errors.New("incompatible_func: " + name)
		}
		funcs[j] = f
	}
	in.funcs.Store(x, funcs)
	return in.host.Export(x), nil
}

// module is the instance as the lazewasm.Guest that its lazewasm.Host calls.
type module struct{ in *Instance }

func (m module) Memory() []byte { return memoryOf(m.in.mod) }

func (m module) Realloc(ctx context.Context, old, oldSize, align, newSize uint32) (uint32, error) {
	stack := &m.in.reallocStack
	*stack = [4]uint64{uint64(old), uint64(oldSize), uint64(align), uint64(newSize)}
	err := m.in.realloc.CallWithStack(ctx, stack[:])
	return uint32(stack[0]), err
}

func (m module) Func(ctx context.Context, x laze.Interface, member uint32, params []uint64) (uint64, error) {
	funcs, _ := m.in.funcs.Load(x)
	stack := &m.in.stack
	copy(stack[:], params)
	err := funcs.([]api.Function)[member].CallWithStack(ctx, stack[:])
	return stack[0], err
}

// memoryOf returns the memory of mod.
func memoryOf(mod api.Module) []byte {
	m := mod.Memory()
	b, _ := m.Read(0, m.Size())
	return b
}

// signature returns the core params and results of the export of member j of x, and whether its
// result is in memory.
func signature(x laze.Interface, j uint32) (params, results []api.ValueType, inMemory bool) {
	for p := range x.Params(j) {
		for _, v := range lazewasm.Params(x.ParamType(j, p)) {
			params = append(params, valueType(v))
		}
	}
	t, ok := x.MemberType(j)
	if !ok {
		return params, nil, false
	}
	return params, []api.ValueType{valueType(lazewasm.Result(t))}, t.ArgKind() != laze.ArgScalar
}

func valueType(v lazewasm.ValType) api.ValueType {
	return [...]api.ValueType{api.ValueTypeI32, api.ValueTypeI64, api.ValueTypeF32, api.ValueTypeF64}[v]
}
