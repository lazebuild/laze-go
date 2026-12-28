package lazeprogram

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"unicode/utf8"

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
	p := program.Program{VIEW: laze.View{Arena: (*laze.Arena)(arena.Static(file, len(file))), Offset: laze.Reserved}}
	work := laze.Work{Memory: make([]byte, len(file)/2)}
	if _, err := laze.Validate(&work, p.VALUE()); err != nil {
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
		if k := x.ParamType(i, j).ArgKind(); k == laze.ArgSink || k == laze.ArgValues {
			return int(j)
		}
	}
	return int(n)
}

// report builds the report of each hole whose filter may replace its value, so that a render puts a
// report without building it.
func (s *Set) report() error {
	a := new(laze.Arena)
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
// other state, so goroutines may render it at once, each with a laze.Work of its own.
type Instance struct {
	set     *Set
	callees []callee
	values  laze.Arena // the values, memory 0 of every render
	slots   []slot     // the slot of each value
	height  uint32
}

// Instantiate links s to impls, one for each interface it imports and uses, in any order. Then it
// reads each value the set uses, in ctx and work, and validates it. A value takes at most half of
// work.Memory, and the instance keeps a copy of it. It fails with a *laze.BindError if
// impls do not match the imports, and with the error of a value that fails or is not valid.
func Instantiate(ctx context.Context, work *laze.Work, s *Set, impls ...laze.Implementation) (*Instance, error) {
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
	for _, x := range bound {
		in.height = max(in.height, 1+x.Implementation.Height())
	}
	for j, h := range p.Hosts().All() {
		k := h.Import()
		i := needs[k].Interface
		member := h.Member()
		c := callee{impl: bound[k].Implementation, member: bound[k].Members[hosts[j]], total: i.Params(member), name: i.Name() + "." + i.MemberName(member)}
		for q := range s.bound.hosts[j] {
			t := i.ParamType(member, uint32(q))
			c.params = append(c.params, b.id(t))
			c.kinds = append(c.kinds, t.ArgKind())
		}
		c.result = noNode
		if t, ok := i.MemberType(member); ok {
			c.result = b.id(t)
		}
		in.callees = append(in.callees, c)
	}
	// Each value as it is in the arena, then its slot.
	offs := make([]uint32, 0, len(values))
	for j, v := range p.Values().All() {
		k := v.Import()
		i := needs[k].Interface
		name := i.Name() + "." + i.MemberName(v.Member())
		t, _ := i.MemberType(v.Member())
		off, err := readValue(ctx, work, bound[k].Implementation, bound[k].Members[values[j]], t, &in.values)
		if err != nil {
			return nil, fmt.Errorf("the value %s: %w", name, err)
		}
		offs = append(offs, off)
	}
	var m machine
	m.r = run{b: b, p: &s.bound}
	m.arenas[0], m.mems[0] = &in.values, in.values.Bytes()
	m.limits.Steps = math.MaxUint64
	for j, v := range p.Values().All() {
		sl, _ := m.read(0, s.bound.types[v.Type()], offs[j], false)
		in.slots = append(in.slots, sl)
	}
	return in, nil
}

// readValue copies the value member of impl, of type t, into to, and returns its offset. impl writes it in half
// of work.Memory, which so bounds it.
func readValue(ctx context.Context, work *laze.Work, impl laze.Implementation, member uint32, t laze.Type, to *laze.Arena) (uint32, error) {
	l := work.Lend(work.Memory, work.Limits)
	defer func() { work.Spent.Add(work.Return(l)) }()
	a, err := work.Arena(uint32(min(len(work.Memory)/2, math.MaxUint32)))
	if err != nil {
		return 0, err
	}
	x := laze.Value{Type: t}
	if x.View, err = t.New(a); err != nil {
		return 0, err
	}
	if err := laze.Call(ctx, impl, work, member, nil, x.View); err != nil {
		return 0, err
	}
	switch _, err := laze.Validate(work, x); {
	case err == laze.ErrTooLarge:
		return 0, err
	case err != nil:
		return 0, fmt.Errorf("it is not valid: %w", err)
	}
	c, err := laze.Copy(to, x)
	return c.View.Offset, err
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

// Call renders the func member with args, one for each of its params. They end with the func's sinks: a
// laze.ArgSink of its output, and for a set that writes HTML a laze.ArgValues of its reports, each a
// value of lazehtml.TypeReport:
//
//	args := []laze.Arg{
//		{Kind: laze.ArgValue, Value: order.VIEW},
//		{Kind: laze.ArgSink, Sink: laze.MakeSink(w)},
//		{Kind: laze.ArgValues, Sink: laze.Sink{Values: laze.ValuesFunc(func(v laze.View) error {
//			log.Print(lazehtml.Report{VIEW: v})
//			return nil
//		})}},
//	}
//	err := laze.Call(ctx, export, &work, member, args, laze.View{})
//
// The output arrives in writes of at most Chunk bytes. A render that fails has written part of it,
// which the caller discards. An error is a *laze.CallError. In it, errors.As finds the *RenderError of
// a limit, a value with no text, a failed call or arguments the export does not take, and errors.Is
// finds the error of a sink that failed, and laze.ErrTooLarge if work can't hold what the render needs.
//
// The calls that a render makes run in ctx and in work, with the limits and the memory that the render has
// left, and so do its sinks. What they spend there counts as the render's. A render allocates nothing but an error. It panics
// if work.Limits gives a depth of more than MaxDepth.
func (e *Export) Call(ctx context.Context, work *laze.Work, member uint32, args []laze.Arg, _ laze.View) error {
	var m machine
	defer m.spend(work)
	err := e.run(ctx, &m, work, member, args)
	if err == nil {
		return nil
	}
	code, message := "call_failed", err.Error()
	var limit laze.Limit
	switch {
	case m.stop == stopRefused:
		code, message = "refused", ""
	case errors.Is(err, laze.ErrTooLarge):
		code, message = "too_large", ""
	case errors.As(err, &limit) && limit != laze.OutputLimit:
		code, message = string(limit), ""
	}
	return &laze.CallError{Code: code, Message: message, Err: err}
}

// run renders, in the order of laze spec/template.md Cost: the arguments, which it validates and whose
// size fixes the limits if work has none, then the program. The sinks of args are afterwards as the render
// left them.
func (e *Export) run(ctx context.Context, m *machine, work *laze.Work, member uint32, args []laze.Arg) error {
	in := e.in
	s := in.set
	p := s.p
	i := e.iface
	if member >= uint32(len(e.funcs)) || e.funcs[member] == noNode {
		return &RenderError{Message: i.Name() + " has no func " + strconv.FormatUint(uint64(member), 10) + " that the set exports"}
	}
	ex := p.Exports().At(e.funcs[member])
	n := i.Params(member)
	if uint32(len(args)) != n {
		plural := "s"
		if n == 1 {
			plural = ""
		}
		return &RenderError{Message: fmt.Sprintf("%s.%s takes %d argument%s, not %d", i.Name(), i.MemberName(member), n, plural, len(args))}
	}
	what := func(j uint32) string {
		name := i.ParamName(member, j)
		return i.Name() + "." + i.MemberName(member) + "'s argument " + name
	}
	f := ex.Func()
	values := s.bound.funcs[f].params
	for j := values; j < n; j++ {
		if args[j].Kind != i.ParamType(member, j).ArgKind() {
			return &RenderError{Message: what(j) + " is not of its type"}
		}
	}
	m.render = render{sink: args[values].Sink, holes: s.holes}
	if n > values+1 {
		m.render.reports = args[values+1].Sink
	}
	defer func() {
		args[values].Sink = m.render.sink
		if n > values+1 {
			args[values+1].Sink = m.render.reports
		}
	}()
	params := args[:values]
	m.r = run{b: s.b, p: &s.bound, values: in.slots}
	m.arenas[0], m.mems[0] = &in.values, in.values.Bytes()
	limits := work.Limits
	limited := limits != laze.Limits{}
	most := uint64(laze.MaxLimitBytes)
	if limited {
		most = min(limits.Bytes, most)
	}
	// size is the size of the arguments, and counted what they count toward the bytes limit
	// before any is bound: 8 each, and the bytes a string or bytes holds or a value in memory spans, with
	// the pointer of a box and the pointer and length of a list.
	var size, counted uint64
	used := uint8(0)
	for j, a := range params {
		t := i.ParamType(member, uint32(j))
		kind := t.ArgKind()
		if counted += 8; counted > most {
			return &RenderError{Message: string(laze.MemoryLimit), Err: laze.MemoryLimit}
		}
		if a.Kind != kind {
			return &RenderError{Message: what(uint32(j)) + " is not of its type"}
		}
		n, span := uint64(len(a.Bytes)), uint64(len(a.Bytes))
		switch kind {
		case laze.ArgScalar:
		case laze.ArgText, laze.ArgBytes:
			if kind == laze.ArgText && !utf8.Valid(a.Bytes) {
				return &RenderError{Message: what(uint32(j)) + ": text that is not UTF-8"}
			}
			m.arenas[used+1], m.mems[used+1] = nil, a.Bytes
		default:
			at, around := a.Value, uint64(0)
			switch kind {
			case laze.ArgList:
				at, around = a.List.View(), 8
			case laze.ArgBox:
				around = 4
			}
			x, err := t.ValidateArg(work, a)
			switch {
			case errors.Is(err, laze.ErrTooLarge):
				return laze.ErrTooLarge
			case err != nil:
				return &RenderError{Message: what(uint32(j)) + ": " + err.Error()}
			}
			n, span = x.Size+around, x.Span+around
			m.arenas[used+1], m.mems[used+1] = at.Arena, at.Arena.Bytes()
		}
		size += 8 + n
		if counted += span; counted > most {
			return &RenderError{Message: string(laze.MemoryLimit), Err: laze.MemoryLimit}
		}
		if kind != laze.ArgScalar {
			used++
		}
	}
	if !limited {
		limits = laze.UntrustedLimits(size)
	}
	if limits.Depth > MaxDepth {
		panic("lazeprogram: a depth limit of more than " + strconv.Itoa(MaxDepth))
	}
	plan := runPlan(s.bound.sizes, len(params), [regions]int{}, [regions]int{regOut: min(maxOut, len(work.Memory)/8)})
	if !m.ready(work, &plan, limits) {
		return laze.ErrTooLarge
	}
	k := uint8(0)
	for j, a := range params {
		t := i.ParamType(member, uint32(j))
		g := s.b.id(t)
		if !m.pay(1) || !m.alloc(8) {
			return m.stopped(in, false)
		}
		var v slot
		switch a.Kind {
		case laze.ArgScalar:
			var ok bool
			if v, ok = scalarSlot(s.b, s.b.data[g], a.Bits); !ok {
				return &RenderError{Message: what(uint32(j)) + " is not a value of its type"}
			}
		case laze.ArgText:
			k++
			n := uint64(len(a.Bytes))
			if !m.payBytes(n) || !m.alloc(n) {
				return m.stopped(in, false)
			}
			v = strSlot(uint64(k), 0, uint32(n))
		case laze.ArgBytes:
			k++
			v = mk(kindListMem, k<<1, 0, uint32(len(a.Bytes)), uint64(s.b.elem(s.b.data[g]))<<32)
		case laze.ArgList:
			k++
			d := s.b.data[g]
			of := kindListMem
			if s.b.nodes[d].kind == layout.NodeKindMap {
				of = kindMapMem
			}
			v = mk(of, k<<1, 0, a.List.Len(), uint64(s.b.elem(d))<<32|uint64(a.List.Offset()))
		default:
			k++
			var ok bool
			if a.Kind == laze.ArgBox {
				// Following a box costs a step.
				if !m.pay(1) {
					return m.stopped(in, false)
				}
				g = s.b.elem(s.b.data[g])
			}
			if v, ok = m.read(k, g, a.Value.Offset, false); !ok {
				return m.stopped(in, false)
			}
		}
		if !m.pushArg(v) {
			return laze.ErrTooLarge
		}
	}
	if limits.Depth == 0 {
		return &RenderError{Message: "define calls nest more than 0 deep"}
	}
	m.render.output, m.render.depth = uint64(limits.Output), limits.Depth
	// The built values are the last memory of the run, for the results of its calls in memory. A set that
	// calls nothing has none.
	var calls callArenas
	if len(in.callees) > 0 {
		var err error
		for _, a := range [...]**laze.Arena{&calls.result, &calls.written, &m.arenas[used+1]} {
			// The work keeps the arenas, and callHost and keep say what each is over.
			if *a, err = work.Arena(0); err != nil {
				return err
			}
		}
		m.kept = used + 1
	}
	var callArgs [maxParams]laze.Arg
	sp, pc := m.enter(f, 0)
	if pc < 0 {
		return laze.ErrTooLarge
	}
	for {
		switch m.exec(sp, pc) {
		case exitDone:
			return nil
		case exitStop:
			return m.stopped(in, true)
		}
		r, ok := m.callHost(ctx, callArgs[:], in.callees, calls)
		if !ok {
			return m.stopped(in, true)
		}
		q := &m.paused
		m.set(q.sp, r)
		sp, pc = q.sp+1, q.pc
	}
}

// scalarSlot returns the slot of the scalar of data node t whose bits are bits, or false if they
// are not a value of it.
func scalarSlot(b *bundles, t uint32, bits uint64) (slot, bool) {
	n := &b.nodes[t]
	switch {
	case !isNumeric(n.kind) && b.typeOf(t).CheckScalar(bits) != nil:
		return slot{}, false
	case n.kind == layout.NodeKindEnum:
		return b.name(t, uint32(bits)), true
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], bits)
	return decode(buf[:], 0, n.load, n.loadTy, 0), true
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
	case stopCost, stopMemory:
		err = m.limited()
		message = err.Error()
		if !ran {
			return &RenderError{Message: message, Err: err}
		}
		at = m.stoppedAt(p)
	case stopRender:
		at, message, err = m.stoppedAt(p), m.msg, m.err
	case stopAt:
		at, message, err = m.pos, m.msg, m.err
	default:
		at, message, err = m.pos, m.code+": "+in.callees[m.host].name+": "+m.msg, m.err
	}
	label, line, col := sourceAt(p, at)
	return &RenderError{Label: label.String(), Line: line, Col: col, Message: message, Err: err}
}

// RenderError is why a render failed, with its place: the label of a source, and the Line and Col
// there, from 1, Col in bytes. Line is 0 for an error at no place, such as an argument a render
// was not given. Err, if not nil, is the cause, which errors.Is and errors.As find: a laze.Limit, or the
// error of the host code that the render called.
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
