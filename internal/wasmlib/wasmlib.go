// Package wasmlib runs liblazec.wasm, the core's compiler, which wasm2go translated to Go (package
// liblazec). The module is a guest of the call ABI (laze spec/abi.md liblaze), and exports the
// interfaces of laze:lib.
package wasmlib

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"laze.build/laze"
	"laze.build/laze/internal/lib"
	"laze.build/laze/internal/wasmlib/liblazec"
	"laze.build/laze/lazewasm"
)

// Lib is an instance of the module. It keeps nothing between calls but its memory. A call
// fails busy during another.
type Lib struct {
	Schemas   lib.Schemas
	Templates lib.Templates
}

// New returns an instance.
func New() *Lib {
	g := &guest{}
	g.host = lazewasm.NewHost(g)
	g.m = liblazec.New(g)
	g.m.X_initialize()
	// The module is built from the schema of internal/lib, so the hashes are equal.
	schemas, err := lib.NewSchemas(g.host.Export(lib.InterfaceSchemas))
	if err != nil {
		panic(err)
	}
	templates, err := lib.NewTemplates(g.host.Export(lib.InterfaceTemplates))
	if err != nil {
		panic(err)
	}
	return &Lib{schemas, templates}
}

// Work returns the work of a call whose arguments take n bytes: room for a copy of them and the claims of
// their validation, and for the claims of a result of 4 MiB more than they take.
func Work(n uint32) *laze.Work { return &laze.Work{Memory: make([]byte, 1<<20+2*uint64(n))} }

// guest is the module as its host calls it, and the WASI that it imports.
type guest struct {
	m    *liblazec.Module
	host *lazewasm.Host
	// stderr is what the module wrote to its stderr: the message of a panic.
	stderr strings.Builder
}

func (g *guest) Memory() []byte { return *g.m.Xmemory().Slice() }

func (g *guest) Realloc(_ context.Context, old, oldSize, align, newSize uint32) (r uint32, err error) {
	defer g.trap(&err)
	return uint32(g.m.Xcabi_realloc(int32(old), int32(oldSize), int32(align), int32(newSize))), nil
}

func (g *guest) Func(_ context.Context, x laze.Interface, member uint32, p []uint64) (r uint64, err error) {
	defer g.trap(&err)
	i := func(k int) int32 { return int32(p[k]) }
	switch name := x.Name() + "." + x.MemberName(member); name {
	case "schemas.build":
		return result(g.m.Xlaze_lib_schemas_build_dyco64(i(0), i(1), i(2), i(3), i(4)))
	case "templates.compile":
		return result(g.m.Xlaze_lib_templates_compile_wk407f(i(0), i(1), i(2), i(3), i(4), i(5), i(6)))
	case "templates.generate":
		return result(g.m.Xlaze_lib_templates_generate_4yll2s(i(0), i(1), i(2), i(3), i(4), i(5), i(6), i(7), i(8), i(9)))
	default:
		return 0, errors.New("no export " + name)
	}
}

// result returns r, the address of a pair, as a core result.
func result(r int32) (uint64, error) { return uint64(uint32(r)), nil }

// trap recovers a trap of the module into err, with what the module wrote to stderr of it.
func (g *guest) trap(err *error) {
	r := recover()
	if r == nil {
		return
	}
	if e, ok := r.(error); ok && g.stderr.Len() == 0 {
		*err = e
		return
	}
	*err = errors.New(strings.TrimSpace(fmt.Sprintf("%v\n%s", r, g.stderr.String())))
}

func (g *guest) Xfd_write(fd, iovs, n, written int32) int32 {
	if fd != 2 {
		return port(g.host.Ports.Write(g.Memory(), uint32(fd), uint32(iovs), uint32(n), uint32(written)))
	}
	total, mem := uint32(0), g.Memory()
	for k := range uint32(n) {
		b, err := lazewasm.Pair(mem, uint32(iovs)+8*k)
		if err != nil {
			panic(err)
		}
		g.stderr.Write(b)
		total += uint32(len(b))
	}
	return port(0, lazewasm.PutTotal(mem, uint32(written), total))
}

func (g *guest) Xfd_read(fd, iovs, n, read int32) int32 {
	return port(g.host.Ports.Read(g.Memory(), uint32(fd), uint32(iovs), uint32(n), uint32(read)))
}

// port returns errno, or traps with err.
func port(errno uint32, err error) int32 {
	if err != nil {
		panic(err)
	}
	return int32(errno)
}

// The module links these for its panics and its hash maps, and none reaches a result. Its
// environment is empty and its clock is at 0, so that a run depends on its input alone.

func (g *guest) Xenviron_get(_, _ int32) int32 { return 0 }

func (g *guest) Xenviron_sizes_get(count, size int32) int32 {
	mem := g.Memory()
	clear(mem[uint32(count):][:4])
	clear(mem[uint32(size):][:4])
	return 0
}

func (g *guest) Xclock_time_get(_ int32, _ int64, to int32) int32 {
	clear(g.Memory()[uint32(to):][:8])
	return 0
}

func (g *guest) Xproc_exit(code int32) { panic(fmt.Errorf("the module exited with %d", code)) }
