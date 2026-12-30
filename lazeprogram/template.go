package lazeprogram

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/program"
	"laze.build/laze/lazehtml"
)

// Set is a compiled template set, loaded with the packages its program names (laze
// spec/program.md Rendering a set). It holds no state, and any number of Instances share it.
type Set struct {
	p     program.Program
	b     *bundles
	bound bound
	links []*laze.Linked // the package of each of the program's links
	holes []hole         // in order of at, their reports in an arena of their own
}

// LoadSet loads a set's .laze file, which holds its program, with packages that hold every package
// it names, and those they import, in any order. It fails if the file does not hold a program of
// this version, or a package it names is not given. The Set keeps file and does not copy it.
//
// The program is trusted to be what lazeschema.CompileSet gave. One that was changed since may
// panic, not stop, or render anything. Load only files you compiled or whose source you trust.
func LoadSet(file []byte, packages ...*laze.Linked) (*Set, error) {
	if len(file) < laze.Reserved || string(file[:laze.Reserved]) != laze.ProgramHeader {
		return nil, errors.New("the file is not a program's .laze file of this laze: bad_header at offset 0")
	}
	p := program.Program{VIEW: laze.View{Arena: laze.OpenArena(file), Offset: laze.Reserved}}
	// Validation takes less than half of the bytes of the value.
	if err := laze.Validate(laze.NewArena(make([]byte, 4<<10+len(file)/2), 0), p.VALUE()); err != nil {
		return nil, fmt.Errorf("the set's program is not valid for version %d, %v: compile the set again, with a laze compile or library that writes version %d", Version, err, Version)
	}
	if v := p.Version(); v != Version {
		return nil, fmt.Errorf("the set's program is of version %d, and this runtime reads version %d: compile the set again, with a laze compile or library that writes version %d", v, Version, Version)
	}
	b, err := loadBundles(packages...)
	if err != nil {
		return nil, err
	}
	links, missing, ok := b.links(noNode, p)
	if !ok {
		return nil, fmt.Errorf("the set's program names the package %s, which is not given: give the packages the set was compiled with, or if one changed, compile the set again", p.Links().At(missing))
	}
	s := &Set{p: p, b: b, bound: b.bind(p, links, noNode)}
	for _, h := range p.Links().All() {
		s.links = append(s.links, b.linked[b.byHash[h.String()]])
	}
	for _, h := range p.Hosts().All() {
		i := p.Imports().At(h.Import())
		s.bound.hosts = append(s.bound.hosts, valueParams(s.interfaceOf(i.Link(), i.Interface()), h.Member()))
	}
	if err := s.report(); err != nil {
		return nil, err
	}
	return s, nil
}

// valueParams returns the number of params of member i of x before the sinks it ends with.
func valueParams(x laze.Interface, i uint32) int {
	n := x.Params(i)
	for j := range n {
		if k := x.ParamType(i, j).Pass(); k == laze.PassSink || k == laze.PassValues {
			return int(j)
		}
	}
	return int(n)
}

// report builds the report of each hole whose filter may replace its value, so that a render puts a
// report without building it.
func (s *Set) report() error {
	for k, f := range s.bound.funcs {
		spans := s.p.Funcs().At(uint32(k)).Spans()
		for pc := uint32(0); int(pc) < len(f.code); {
			op, x := program.Opcode(f.code[pc]&0xff), f.code[pc]>>8
			filter, reports := lazehtml.FilterUrl, op == program.OpcodeEmit
			switch program.Escaper(x) {
			case program.EscaperUrl:
			case program.EscaperResourceComponent:
				filter = lazehtml.FilterResourceComponent
			default:
				reports = false
			}
			if reports {
				label, line, col := sourceAt(s.p, spanAt(spans, pc))
				a := laze.NewArena(make([]byte, 32+label.Len()), 0)
				r, err := lazehtml.NewReport(a)
				if err != nil {
					return err
				}
				l, err := a.NewString(label.String())
				if err != nil {
					return err
				}
				r.SetLabel(l)
				r.SetLine(line)
				r.SetCol(col)
				r.SetFilter(filter)
				s.holes = append(s.holes, hole{uint64(k)<<32 | uint64(pc), r.VIEW})
			}
			pc += 1 + extraWords(op, x)
		}
	}
	return nil
}

// interfaceOf returns interface index of the package of link, as typeRef numbers links.
func (s *Set) interfaceOf(link, index uint32) laze.Interface {
	return laze.Interface{Linked: s.links[link-1], Index: index}
}

// Imports returns the interfaces the set imports and uses, in the order of its program.
// Instantiate takes an implementation of each.
func (s *Set) Imports() []laze.Interface {
	var out []laze.Interface
	for _, i := range s.p.Imports().All() {
		out = append(out, s.interfaceOf(i.Link(), i.Interface()))
	}
	return out
}

// Instance is a Set linked to an implementation of each interface it imports (laze
// spec/interface.md Instantiate). It reads each value it uses once, when it is made, and holds no
// other state, so goroutines may render it at once, each with a laze.Arena of its own.
type Instance struct {
	set     *Set
	callees []callee
	values  *laze.Arena // the values, memory 0 of every render, in an arena that nothing is added to
	slots   []slot      // the slot of each value
	height  uint32
}

// Instantiate links s to impls, one for each interface it imports and uses, in any order. Then it reads each
// value that the set uses, in ctx, and validates it. It works in a, and leaves nothing there: the instance
// keeps a copy of the values. A set that imports no values needs nothing of a, so new(laze.Arena) does.
//
// It fails with a *laze.BindError if impls do not match the imports, and with the error of a value that fails
// or is not valid.
func Instantiate(ctx context.Context, a *laze.Arena, s *Set, impls ...laze.Implementation) (*Instance, error) {
	p := s.p
	b := s.b
	imports := p.Imports()
	// The members each import uses: its values, then its funcs.
	needs := make([]laze.Need, imports.Len())
	for k, i := range imports.All() {
		needs[k].Interface = s.interfaceOf(i.Link(), i.Interface())
	}
	at := func(k, member uint32) int {
		needs[k].Members = append(needs[k].Members, member)
		return len(needs[k].Members) - 1
	}
	values := make([]int, 0, p.Values().Len())
	for _, v := range p.Values().All() {
		values = append(values, at(v.Import(), v.Member()))
	}
	hosts := make([]int, 0, p.Hosts().Len())
	for _, h := range p.Hosts().All() {
		hosts = append(hosts, at(h.Import(), h.Member()))
	}
	bound, err := laze.Bind(needs, impls)
	if err != nil {
		return nil, err
	}
	in := &Instance{set: s, height: 1}
	for k, x := range bound {
		if in.height = max(in.height, 1+x.Implementation.Height()); in.height > laze.MaxHeight {
			i := needs[k].Interface
			return nil, &laze.BindError{Code: "instance_height", Package: i.Package(), Interface: i.Name()}
		}
	}
	for j, h := range p.Hosts().All() {
		k := h.Import()
		i := needs[k].Interface
		member := h.Member()
		c := callee{impl: bound[k].Implementation, member: bound[k].Members[hosts[j]], total: i.Params(member), name: i.Name() + "." + i.MemberName(member)}
		for q := range s.bound.hosts[j] {
			t := i.ParamType(member, uint32(q))
			c.params = append(c.params, b.id(t))
			c.passes = append(c.passes, t.Pass())
		}
		c.result = noNode
		if t, ok := i.MemberType(member); ok {
			c.result, c.pass = b.id(t), t.Pass()
		}
		in.callees = append(in.callees, c)
	}
	if len(values) == 0 {
		in.values = new(laze.Arena)
		return in, nil
	}
	err = (*arena.Arena)(a).Sub(func(sub *arena.Arena) error {
		if err := in.read(ctx, (*laze.Arena)(sub), bound, values); err != nil {
			return err
		}
		in.values = laze.OpenArena(slices.Clone(sub.Bytes()))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return in, nil
}

// read reads the values that the set uses into a, each from the implementation of its import, as the member
// of it that members gives.
func (in *Instance) read(ctx context.Context, a *laze.Arena, bound []laze.Bound, members []int) error {
	s, b := in.set, in.set.b
	var m machine
	m.r = run{b: b, p: &s.bound}
	m.setMem(0, a)
	m.setMem(self, a)
	m.a = (*arena.Arena)(a)
	for j, v := range s.p.Values().All() {
		k := v.Import()
		from := s.p.Imports().At(k)
		i := s.interfaceOf(from.Link(), from.Interface())
		t, _ := i.MemberType(v.Member())
		bits, err := laze.Call(ctx, a, bound[k].Implementation, bound[k].Members[members[j]], nil)
		if err != nil {
			return fmt.Errorf("the value %s.%s: %w", i.Name(), i.MemberName(v.Member()), err)
		}
		x := laze.Arg{Arena: a, Bits: bits}
		s, somes, ok := m.passed(0, s.bound.types[v.Type()], t.Pass(), x)
		if !ok {
			return laze.ErrTooLarge
		}
		in.slots = append(in.slots, s.withSomes(uint16(somes)))
	}
	return nil
}

// Export returns the export of the interface name of the set's package, which its world exports,
// or false if the world exports none of that name.
func (in *Instance) Export(name string) (*Export, bool) {
	s := in.set
	es := s.p.Exports()
	for k := range es.Len() {
		e := es.At(k)
		i := s.interfaceOf(e.Link(), e.Interface())
		if i.Name() != name {
			continue
		}
		x := &Export{in: in, iface: i, funcs: make([]uint32, i.Members())}
		for j := range x.funcs {
			x.funcs[j] = noNode
		}
		for j := k; j < es.Len(); j++ {
			if f := es.At(j); f.Link() == e.Link() && f.Interface() == e.Interface() {
				x.funcs[f.Member()] = j
			}
		}
		return x, true
	}
	return nil, false
}

// Export is an interface that an Instance exports. It is an implementation of the interface, so
// generated code renders its funcs, and another set links to it.
type Export struct {
	in    *Instance
	iface laze.Interface
	funcs []uint32 // the index in the program's exports of each member, or noNode
}

// Interface returns the interface it exports.
func (e *Export) Interface() laze.Interface { return e.iface }

// Height returns how many instances its calls pass through: 1, and its instance's imports'.
func (e *Export) Height() uint32 { return e.in.height }

// Run renders the func member with args, one for each of its params. They end with the func's sinks: a
// laze.PassSink of its output, and for a set that writes HTML a laze.PassValues of its reports, each a
// value of lazehtml.TypeReport:
//
//	_, err := laze.Call(ctx, a, export, member, []laze.Arg{
//		order.VIEW.Arg(),
//		{Stream: w},
//		{Stream: laze.ValuesFunc(func(v laze.View) error {
//			log.Print(lazehtml.Report{VIEW: v})
//			return nil
//		})},
//	})
//
// The render's own text arrives in writes of at most Chunk bytes, or of about a 32nd of the free bytes of a if that
// is less. So 512 KiB give the largest writes, and a sink whose writes are slow may want a bufio.Writer with less.
//
// A render that fails has written part of its text, which the caller discards. Its error is a *RenderError, or a
// *laze.CallError of the code refused for a sink that failed. errors.Is finds laze.ErrTooLarge if a had no room for
// what the render needs, laze.ErrCostLimit if it had no steps left, and the error of the sink or of the host code
// that failed.
//
// The calls that a render makes and its sinks have the same arena, and so the memory and the steps that the
// render has left. What a sink or a func without a result adds to it stays, and all else is given back. The
// package doc says what memory a render needs.
func (e *Export) Run(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg) (uint64, error) {
	return 0, e.run(ctx, a, member, args)
}

// run renders, in the order of laze spec/template.md Cost: the arguments, then the program. The call that it runs in
// drops what a render that fails has built.
func (e *Export) run(ctx context.Context, a *laze.Arena, member uint32, args []laze.Arg) error {
	in := e.in
	s := in.set
	i := e.iface
	m := begin(a)
	defer m.end(a)
	if member >= uint32(len(e.funcs)) || e.funcs[member] == noNode {
		return &RenderError{Message: i.Name() + " has no func " + strconv.FormatUint(uint64(member), 10) + " that the set exports"}
	}
	f := s.p.Exports().At(e.funcs[member]).Func()
	values := s.bound.funcs[f].params
	m.render = render{out: args[values].Stream.(io.Writer), holes: s.holes, text: &(*arena.Arena)(a).Call().Text}
	if n := values + 1; n < uint32(len(args)) && args[n].Stream.(arena.Given).Given() != nil {
		m.render.reports = args[n].Stream.(laze.Values)
	}
	m.r = run{b: s.b, p: &s.bound, values: in.slots}
	m.setMem(0, in.values)
	if !m.ready(a, s.bound.sizes, int(values)) {
		return laze.ErrTooLarge
	}
	k := uint8(0)
	for j, x := range args[:values] {
		t := i.ParamType(member, uint32(j))
		pass := t.Pass()
		mem := uint8(self)
		if pass != laze.PassBits && x.Arena != nil {
			k++
			mem = k
			m.setMem(k, x.Arena)
		}
		if !m.pay(1) {
			return m.stopped(in, false)
		}
		d := s.b.data[s.b.id(t)]
		var v slot
		ok := true
		if pass == laze.PassPlace {
			if s.b.nodes[d].kind == layout.NodeKindBox {
				// Following a box costs a step.
				ok, d = m.pay(1), s.b.elem(d)
			}
			if ok {
				v, ok = m.read(mem, d, x.View().Offset, false)
			}
		} else if v, _, ok = m.passed(mem, d, pass, x); ok && v.kind() == kindStr && pass == laze.PassRange {
			ok = m.payBytes(uint64(v.a()))
		}
		if !ok {
			return m.stopped(in, false)
		}
		m.set(j, v)
	}
	var call [laze.MaxParams]laze.Arg
	sp, pc := m.enter(f, 0)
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

// scalarSlot returns the slot of the scalar of data node t whose bits are bits.
func scalarSlot(b *bundles, t uint32, bits uint64) slot {
	n := &b.nodes[t]
	if n.kind == layout.NodeKindEnum {
		return b.name(t, uint32(bits))
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], bits)
	return decode(buf[:], 0, n.load, n.loadTy, 0)
}

// stopped returns the error of a stop of a render, at the instruction that stopped it or its call
// if it ran.
func (m *machine) stopped(in *Instance, ran bool) error {
	p := in.set.p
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
		at = m.stoppedAt(p)
	case stopRender:
		at, message = m.stoppedAt(p), m.msg
	default:
		at, message, err = m.pos, m.code+": "+in.callees[m.host].name+": "+m.msg, m.err
	}
	label, line, col := sourceAt(p, at)
	return &RenderError{Label: label.String(), Line: line, Col: col, Message: message, Err: err}
}

// RenderError is why a render failed, with its place: the label of a source, and the Line and Col
// there, from 1, Col in bytes. Line is 0 for an error at no place, such as a member that the set does not export,
// or steps that ran out at the arguments. Err, if not nil, is the cause, which errors.Is and errors.As find:
// laze.ErrCostLimit, or the error of the host code that the render called.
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
