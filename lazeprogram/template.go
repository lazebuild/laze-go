package lazeprogram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/program"
)

// Set is a compiled template set (laze spec/program.md Rendering a set). It is safe for concurrent use, and any number
// of Instances share it.
type Set struct {
	p     *Packages
	bound bound
}

// LoadSet loads a set's .laze file, which holds its program. It fails if the file does not hold a program of this
// version, or names a package that is not loaded. The Set keeps file and does not copy it.
//
// The program is trusted to be what lazeschema.CompileSet gave. One that was changed since may
// panic, not stop, or render anything. Load only files you compiled or whose source you trust.
func (p *Packages) LoadSet(file []byte) (*Set, error) {
	if len(file) < laze.Reserved || string(file[:laze.Reserved]) != laze.ProgramHeader {
		return nil, errors.New("lazeprogram: the file is not a program's .laze file of this laze: bad_header at offset 0")
	}
	view := program.Program{VIEW: laze.View{Arena: laze.OpenArena(file), Offset: laze.Reserved}}
	// Validation takes less than half of the bytes of the value.
	if err := laze.Validate(laze.NewArena(make([]byte, 4<<10+len(file)/2), math.MaxUint64), view); err != nil {
		return nil, fmt.Errorf("lazeprogram: the set's program is not valid for version %d, %v: compile the set again, with a laze that writes version %d", Version, err, Version)
	}
	const what = "the set"
	if err := readable(view, what); err != nil {
		return nil, err
	}
	b, err := p.bind(view, noNode, what)
	if err != nil {
		return nil, err
	}
	s := &Set{p, b}
	for _, h := range view.Hosts().All() {
		s.bound.hosts = append(s.bound.hosts, p.signature(s.imported(h.Import()), h.Member()))
	}
	return s, nil
}

// interfaceOf returns interface index of the package of link, as the program numbers its links.
func (s *Set) interfaceOf(link, index uint32) laze.Interface {
	return laze.Interface{Linked: s.p.linked[s.bound.links[link]], Index: index}
}

// imported returns the interface that import i of the program names.
func (s *Set) imported(i uint32) laze.Interface {
	x := s.bound.view.Imports().At(i)
	return s.interfaceOf(x.Link(), x.Interface())
}

// Imports returns the interfaces the set imports and uses, in the order of its program.
// Instantiate takes an implementation of each.
func (s *Set) Imports() []laze.Interface {
	var out []laze.Interface
	for i := range s.bound.view.Imports().Len() {
		out = append(out, s.imported(i))
	}
	return out
}

// Instance is a Set linked to an implementation of each interface it imports (laze
// spec/interface.md Instantiate). It reads each value it uses once, when it is made, and holds no
// other state, so goroutines may render it at once, each with a laze.Arena of its own.
type Instance struct {
	set     *Set
	callees []callee    // the funcs that the set calls
	values  *laze.Arena // the values that it uses, memory 0 of every render
	slots   []slot      // the slot of each value
}

// Instantiate links s to impls, one for each interface it imports and uses, in any order. Then it calls each value
// that the set uses, in ctx, once.
//
// The calls run in a, which is scratch: Instantiate gives back what it takes, and the Instance has a copy of what a
// holds after the calls. So pass an arena that holds nothing else. A set that imports no values needs none, so
// new(laze.Arena) does.
//
// It fails with a *laze.BindError if impls do not match the imports, and with the error of a value that fails
// or is not valid.
func Instantiate(ctx context.Context, a *laze.Arena, s *Set, impls ...laze.Implementation) (*Instance, error) {
	in := &Instance{set: s}
	used := make([]bool, len(impls))
	var from []callee // of each value
	// The values and the funcs are in the order of their imports.
	values, hosts := s.bound.view.Values(), s.bound.view.Hosts()
	v, h := uint32(0), uint32(0)
	for k := range s.bound.view.Imports().Len() {
		x := s.imported(k)
		i, err := x.Find(impls)
		if err != nil {
			return nil, err
		}
		used[i] = true
		c := callee{impl: impls[i]}
		for ; v < values.Len() && values.At(v).Import() == k; v++ {
			if c.member, err = x.MemberIn(c.impl.Interface(), values.At(v).Member()); err != nil {
				return nil, err
			}
			from = append(from, c)
		}
		for ; h < hosts.Len() && hosts.At(h).Import() == k; h++ {
			if c.member, err = x.MemberIn(c.impl.Interface(), hosts.At(h).Member()); err != nil {
				return nil, err
			}
			in.callees = append(in.callees, c)
		}
	}
	if i := slices.Index(used, false); i >= 0 {
		x := impls[i].Interface()
		return nil, &laze.BindError{Code: "unused_interface", Package: x.Package(), Interface: x.Name()}
	}
	if err := in.read(ctx, a, from); err != nil {
		return nil, err
	}
	return in, nil
}

// read calls each value that the set uses, a member of from, and copies what they give.
func (in *Instance) read(ctx context.Context, a *laze.Arena, from []callee) error {
	s := in.set
	scratch := (*arena.Arena)(a)
	mark := scratch.Mark()
	defer scratch.Release(&mark)
	m := machine{r: run{Packages: s.p, p: &s.bound}}
	m.a = scratch
	m.setMem(0, a)
	for j, v := range s.bound.view.Values().All() {
		bits, err := laze.Call(ctx, a, from[j].impl, from[j].member, nil)
		x := s.imported(v.Import())
		if err != nil {
			return fmt.Errorf("the value %s: %w", nameOf(x, v.Member()), err)
		}
		t, _ := x.MemberType(v.Member())
		r, somes, ok := m.passed(0, param{s.bound.types[v.Type()], t.Pass()}, laze.Arg{Arena: a, Bits: bits})
		if !ok {
			return laze.ErrTooLarge
		}
		in.slots = append(in.slots, r.withSomes(uint16(somes)))
	}
	in.values = laze.OpenArena(bytes.Clone(a.Bytes()))
	return nil
}

// nameOf returns the name of member i of x as an error gives it, such as site.price.
func nameOf(x laze.Interface, i uint32) string { return x.Name() + "." + x.MemberName(i) }

// Export returns the export of the interface name of the set's package, which its world exports,
// or false if the world exports none of that name.
func (in *Instance) Export(name string) (*Export, bool) {
	s := in.set
	for k, e := range s.bound.view.Exports().All() {
		x := s.interfaceOf(e.Link(), e.Interface())
		if x.Name() != name {
			continue
		}
		// The members of an interface follow one another, in order.
		out := &Export{in: in, iface: x, first: k}
		for i := range x.Members() {
			out.members = append(out.members, s.p.signature(x, i))
		}
		return out, true
	}
	return nil, false
}

// Export is an interface that an Instance exports. It is an implementation of the interface, so
// generated code renders its funcs, and another set links to it.
type Export struct {
	in      *Instance
	iface   laze.Interface
	first   uint32 // the index in the program's exports of its first member
	members []signature
}

// Interface returns the interface it exports.
func (e *Export) Interface() laze.Interface { return e.iface }

// Run renders the func member with args, one for each of its params. They end with the func's sinks: a
// laze.PassSink of its output, and for a set that writes HTML a laze.PassValues of its reports, each a
// value of lazehtml.TypeReport:
//
//	_, err := laze.Call(ctx, a, export, member, []laze.Arg{
//		order.VIEW.Arg(),
//		{Stream: w},
//		{Stream: laze.ValuesFunc(func(r lazehtml.Report) error {
//			log.Print(r)
//			return nil
//		})},
//	})
//
// The render's own text arrives in writes of at most Chunk bytes, or of about a 32nd of the free bytes of a if that
// is less. So 512 KiB give the largest writes, and a sink whose writes are slow may want a bufio.Writer with less.
//
// A render that fails has written part of its text, which the caller discards. Its error is a *RenderError, or a
// *laze.CallError of the code refused for a sink that failed. errors.Is finds laze.ErrTooLarge if a had no room for
// what the render needs, laze.ErrCostLimit if it had too few steps, and the error of the sink or of the host code
// that failed.
//
// The funcs that a render calls have the same arena, and so the memory and the steps that the render has left. A
// render gives back all that it took of the memory. The package doc says what it needs.
func (e *Export) Run(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	return 0, e.run(ctx, a, member, args)
}

// run renders, in the order of laze spec/template.md Cost: the arguments, then the program. The call that it runs in
// drops what a render that fails has built.
func (e *Export) run(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg) error {
	in := e.in
	s := in.set
	params := e.members[member].params
	m := begin(a)
	defer m.end(a)
	m.render.out = args[len(params)].Stream.(io.Writer)
	if n := len(params) + 1; n < len(args) {
		m.render.reports = args[n].Stream.(laze.Values)
	}
	m.r = run{Packages: s.p, p: &s.bound, values: in.slots}
	m.setMem(0, in.values)
	if !m.ready(a, s.bound.sizes, len(params)) {
		return laze.ErrTooLarge
	}
	k := uint8(0)
	for j, p := range params {
		x, mem := args[j], uint8(self)
		if p.pass != laze.PassBits && x.Arena != nil {
			k++
			mem = k
			m.setMem(k, x.Arena)
		}
		if !m.pay(1) {
			return m.stopped(in, false)
		}
		var v slot
		ok := true
		if p.pass == laze.PassPlace {
			d := p.node
			if n := &s.p.nodes[d]; n.kind == layout.NodeKindBox {
				// Following a box costs a step.
				ok, d = m.pay(1), n.elem
			}
			if ok {
				v, ok = m.read(mem, d, x.View().Offset, false)
			}
		} else {
			v, _, ok = m.passed(mem, p, x)
		}
		if !ok {
			return m.stopped(in, false)
		}
		m.set(j, v)
	}
	var call [laze.MaxParams]laze.Arg
	sp, pc := m.enter(s.bound.view.Exports().At(e.first+member).Func(), 0)
	for pc >= 0 {
		switch m.exec(sp, pc) {
		case exitDone:
			return nil
		case exitStop:
			return m.stopped(in, true)
		}
		r, ok := m.callHost(ctx, in.callees, &call)
		if !ok {
			return m.stopped(in, true)
		}
		q := &m.paused
		m.set(q.sp, r)
		sp, pc = q.sp+1, q.pc
	}
	return laze.ErrTooLarge
}

// stopped returns the error of a stop of a render, at the instruction that stopped it or its call
// if it ran.
func (m *machine) stopped(in *Instance, ran bool) error {
	var at uint32
	var message string
	var err error
	switch m.stop {
	case stopArena:
		return laze.ErrTooLarge
	case stopRefused:
		return m.err
	case stopCost:
		err = laze.ErrCostLimit
		message = err.Error()
		if !ran {
			return &RenderError{Message: message, Err: err}
		}
		at = m.spanAt(m.at[0], m.at[1])
	case stopRender:
		at, message = m.spanAt(m.at[0], m.at[1]), m.msg
	default:
		h := m.r.p.view.Hosts().At(m.paused.host)
		name := nameOf(in.set.imported(h.Import()), h.Member())
		at, message, err = m.paused.offset, m.code+": "+name+": "+m.msg, m.err
	}
	label, line, col := sourceAt(m.r.p.view, at)
	return &RenderError{Label: label.String(), Line: line, Col: col, Message: message, Err: err}
}

// RenderError is why a render failed, with its place: the label of a source, and the Line and Col
// there, from 1, Col in bytes. Line is 0 if the steps ran out at the arguments, before the program ran. Err, if
// not nil, is the cause, which errors.Is and errors.As find: laze.ErrCostLimit, or the error of the host code that
// the render called.
type RenderError struct {
	Label     string
	Line, Col uint32
	Message   string
	Err       error
}

func (e *RenderError) Unwrap() error { return e.Err }

func (e *RenderError) Error() string {
	if e.Line == 0 {
		return e.Message
	}
	return e.Label + ":" + strconv.FormatUint(uint64(e.Line), 10) + ":" + strconv.FormatUint(uint64(e.Col), 10) + ": " + e.Message
}
