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
	"laze.build/laze/internal/valid"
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
	var work laze.Arena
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
// other state, so goroutines may render it at once, each in a work arena of its own.
type Instance struct {
	set     *Set
	callees []callee
	values  laze.Arena // the values, memory 0 of every render
	slots   []slot     // the slot of each value
	height  uint32
}

// Instantiate links s to impls, one for each interface it imports and uses, in any order. Then it
// reads each value the set uses, in ctx, and validates it. It fails with a *laze.BindError if
// impls do not match the imports, and with the error of a value that fails or is not valid.
func Instantiate(ctx context.Context, s *Set, impls ...laze.Implementation) (*Instance, error) {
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
		c := callee{impl: bound[k].Implementation, member: bound[k].Members[hosts[j]], name: i.Name() + "." + i.MemberName(member)}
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
	var out, work laze.Arena
	offs := make([]uint32, 0, len(values))
	for j, v := range p.Values().All() {
		k := v.Import()
		i := needs[k].Interface
		name := i.Name() + "." + i.MemberName(v.Member())
		t, _ := i.MemberType(v.Member())
		out.Reset()
		call := laze.Call{Out: &out}
		bits, err := bound[k].Implementation.Call(ctx, bound[k].Members[values[j]], nil, &call)
		fail := func(code, message string) error {
			return fmt.Errorf("the value %s: %w", name, &laze.CallError{Code: code, Message: message})
		}
		if err != nil {
			var ce *laze.CallError
			switch {
			case errors.Is(err, laze.ErrTooLarge):
				return nil, fail("too_large", "")
			case !errors.As(err, &ce):
				return nil, fail("call_failed", err.Error())
			}
			return nil, fmt.Errorf("the value %s: %w", name, err)
		}
		if t.ArgKind() == laze.ArgScalar {
			if t.CheckScalar(bits) != nil {
				return nil, fail("call_failed", "it is not a value of its type")
			}
			if storeScalar(&b.nodes[b.data[b.id(t)]], bits, &out) != nil {
				return nil, fail("too_large", "")
			}
		}
		x := laze.Value{Type: t, View: laze.View{Arena: &out, Offset: laze.Reserved}}
		if _, err := laze.Validate(&work, x); err != nil {
			if errors.Is(err, laze.ErrTooLarge) {
				return nil, fail("too_large", "")
			}
			return nil, fail("call_failed", "its value is not valid: "+err.Error())
		}
		c, err := laze.Copy(&in.values, x)
		if err != nil {
			return nil, fail("too_large", "")
		}
		offs = append(offs, c.View.Offset)
	}
	var m machine
	m.r = run{b: b, p: &s.bound}
	m.r.arenas[0], m.r.mems[0] = &in.values, in.values.Bytes()
	m.limits.Steps = math.MaxUint64
	for j, v := range p.Values().All() {
		sl, _ := m.read(0, s.bound.types[v.Type()], offs[j], false)
		in.slots = append(in.slots, sl)
	}
	return in, nil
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

// Export is an interface that an Instance exports. It is an implementation of the interface, so a
// generated client renders its funcs, and another set links to it. Render renders a func by its index.
type Export struct {
	in    *Instance
	iface laze.Interface
	funcs []uint32 // the index in the program's exports of each member, or noNode
}

// Interface returns the interface it exports.
func (e *Export) Interface() laze.Interface { return e.iface }

// Height returns how many instances its calls pass through: 1, and its instance's imports'.
func (e *Export) Height() uint32 { return e.in.height }

// Call renders the func member to the sinks its args end with, as Render does, with call.Out as its
// work arena. A failure is a *laze.CallError, whose Err is the *RenderError of a render that failed.
func (e *Export) Call(ctx context.Context, member uint32, args []laze.Arg, call *laze.Call) (uint64, error) {
	st := begin(call.Out)
	defer st.end()
	err := e.run(ctx, st, call.Out, member, args, call.Limits)
	call.Spent = st.m.spent()
	var re *RenderError
	switch {
	case err == nil:
		return 0, nil
	case st.m.stop == stopRefused:
		return 0, &laze.CallError{Code: "refused", Err: err}
	case errors.Is(err, laze.ErrTooLarge):
		return 0, &laze.CallError{Code: "too_large"}
	case errors.As(err, &re) && re.Limit != "":
		return 0, &laze.CallError{Code: string(re.Limit), Err: err}
	}
	return 0, &laze.CallError{Code: "call_failed", Message: err.Error(), Err: err}
}

// RenderOptions are the options of a render. The zero value is what Export.Render uses.
type RenderOptions struct {
	// Limits, if not nil, are the render's limits. Else they are laze.UntrustedLimits of the size of its
	// arguments (laze spec/template.md Values): 8 for each, the region bytes of one in memory,
	// and the bytes of a string or a list of u8.
	Limits *laze.Limits
	// Spent, if not nil, is set when the render ends: its steps, and the bytes of the values it
	// built.
	Spent *laze.Spent
}

// Render is RenderOptions{}.Render(ctx, e, work, member, args).
func (e *Export) Render(ctx context.Context, work *laze.Arena, member uint32, args []laze.Arg) error {
	return RenderOptions{}.Render(ctx, e, work, member, args)
}

// Render renders the func member of e's interface with args, one for each of its params, in the work
// arena work. The args end with the func's sinks: a laze.ArgSink of its output, and for a set that
// writes HTML a laze.ArgValues of its reports, each a value of lazehtml.TypeReport:
//
//	args := []laze.Arg{
//		{Kind: laze.ArgValue, Value: order.VIEW},
//		{Kind: laze.ArgSink, Sink: w},
//		{Kind: laze.ArgValues, Values: laze.ValuesFunc(func(v laze.View) error {
//			log.Print(lazehtml.Report{VIEW: v})
//			return nil
//		})},
//	}
//	err := export.Render(ctx, &work, member, args)
//
// The output arrives in writes of at most Chunk bytes. Render validates each argument in memory first.
// A render that fails has written part of its output, which the caller discards. A *RenderError is a
// limit, a value with no text, a failed call or arguments the export does not take. laze.ErrTooLarge
// means work can't hold what the render needs. A sink that fails ends the render, which returns the
// sink's error. Host calls run in ctx.
//
// The render uses only the free space of work, and leaves its values and top as they were. The calls of
// an instance that imports an interface use four arenas that work keeps, made by the first render and
// reused by the next. A set that is called keeps four more in one of them. What a render and all its
// calls hold at once is at most the max of work together, and a render that needs more fails with
// laze.ErrTooLarge. The buffers can be larger than what they hold, but stay within a few times the max
// however high the instance. A render in an arena that has rendered as much allocates nothing but an
// error, unless its buffers are so much larger than what they hold that it gives some back. It panics
// if o.Limits gives a depth of more than MaxDepth.
func (o RenderOptions) Render(ctx context.Context, e *Export, work *laze.Arena, member uint32, args []laze.Arg) error {
	st := begin(work)
	defer st.end()
	err := e.run(ctx, st, work, member, args, o.Limits)
	if o.Spent != nil {
		*o.Spent = st.m.spent()
	}
	return err
}

// run renders, in the order of laze spec/template.md Cost: the arguments, which it validates and whose
// size fixes the limits if l is nil, then the program.
func (e *Export) run(ctx context.Context, st *state, work *laze.Arena, member uint32, args []laze.Arg, l *laze.Limits) error {
	in := e.in
	s := in.set
	p := s.p
	i := e.iface
	// A render that fails before it runs spends nothing.
	st.m.limit(laze.Limits{})
	st.m.stop = stopNone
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
	st.out = render{sink: args[values].Sink, holes: s.holes}
	if n > values+1 {
		st.out.reports = args[values+1].Values
	}
	args = args[:values]
	m := &st.m
	m.r = run{b: s.b, p: &s.bound, values: in.slots, enc: &st.enc, out: &st.out}
	m.r.arenas[0], m.r.mems[0] = &in.values, in.values.Bytes()
	plan := runPlan(s.bound.sizes, len(args), [regions]int{}, [regions]int{regOut: 2 * Chunk})
	if !m.ready((*arena.Arena)(work), &plan, laze.Limits{}) {
		return laze.ErrTooLarge
	}
	most := uint64(laze.MaxLimitBytes)
	if l != nil {
		most = min(l.Bytes, laze.MaxLimitBytes)
	}
	// size is the size of the arguments, and counted what they count toward the bytes limit
	// before any is bound: 8 each, and the bytes a string or bytes holds or a value in memory spans, with
	// the pointer of a box and the pointer and length of a list.
	var size, counted uint64
	used := uint8(0)
	for j, a := range args {
		t := i.ParamType(member, uint32(j))
		kind := t.ArgKind()
		if counted += 8; counted > most {
			return &RenderError{Message: string(laze.MemoryLimit), Limit: laze.MemoryLimit}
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
			m.r.arenas[used+1], m.r.mems[used+1] = nil, a.Bytes
		default:
			at, around := a.Value, uint64(0)
			var err error
			switch kind {
			case laze.ArgList:
				at, around = a.List.View(), 8
				n, span, err = valid.List(t.Linked, t.Index, at.Arena.Bytes(), at.Offset, a.List.Len(), m.work, &m.memory)
			case laze.ArgBox:
				around = 4
				t = s.b.typeOf(s.b.elem(s.b.data[s.b.id(t)]))
				fallthrough
			default:
				n, span, err = valid.In(t.Linked, t.Index, at.Arena.Bytes(), at.Offset, m.work, &m.memory)
			}
			switch {
			case errors.Is(err, valid.ErrArena):
				return laze.ErrTooLarge
			case err != nil:
				return &RenderError{Message: what(uint32(j)) + ": " + err.Error()}
			}
			n, span = n+around, span+around
			m.r.arenas[used+1], m.r.mems[used+1] = at.Arena, at.Arena.Bytes()
		}
		size += 8 + n
		if counted += span; counted > most {
			return &RenderError{Message: string(laze.MemoryLimit), Limit: laze.MemoryLimit}
		}
		if kind != laze.ArgScalar {
			used++
		}
	}
	limits := laze.UntrustedLimits(size)
	if l != nil {
		limits = *l
	}
	if limits.Depth > MaxDepth {
		panic("lazeprogram: a depth limit of more than " + strconv.Itoa(MaxDepth))
	}
	m.limit(limits)
	k := uint8(0)
	for j, a := range args {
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
	st.out.output, st.out.depth = uint64(limits.Output), limits.Depth
	// The results in memory are the last memory of the run, which only grows. A set that calls
	// nothing has none.
	kept := used + 1
	if len(in.callees) > 0 {
		st.calls[2].Reset()
		m.r.arenas[kept], m.r.mems[kept] = &st.calls[2], st.calls[2].Bytes()
	}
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
		r, ok := m.callHost(ctx, st, in.callees, kept)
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
	case b.typeOf(t).CheckScalar(bits) != nil:
		return slot{}, false
	case n.kind == layout.NodeKindEnum:
		return b.name(t, uint32(bits)), true
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], bits)
	return decode(buf[:], 0, n.load, n.loadTy, 0), true
}

// storeScalar writes the scalar of node n whose bits are bits into out, emptied, as a result in
// memory. It fails with laze.ErrTooLarge.
func storeScalar(n *node, bits uint64, out *laze.Arena) error {
	out.Reset()
	v, err := out.New(n.size, n.align)
	if err != nil {
		return err
	}
	for i := range n.size {
		v.PutU8(i, uint8(bits>>(8*i)))
	}
	return nil
}

// stopped returns the error of a stop of a render, at the instruction that stopped it or its call
// if it ran.
func (m *machine) stopped(in *Instance, ran bool) error {
	p := in.set.p
	var at uint32
	var message string
	switch m.stop {
	case stopArena:
		return laze.ErrTooLarge
	case stopRefused:
		return m.err
	case stopCost, stopMemory:
		message = string(m.limited())
		if !ran {
			return &RenderError{Message: message, Limit: m.limited()}
		}
		at = m.stoppedAt(p)
	case stopRender:
		at, message = m.stoppedAt(p), m.msg
	case stopAt:
		at, message = m.pos, m.msg
	default:
		at, message = m.pos, m.code+": "+in.callees[m.host].name+": "+m.msg
	}
	label, line, col := sourceAt(p, at)
	return &RenderError{Label: label.String(), Line: line, Col: col, Message: message, Limit: m.limited()}
}

// RenderError is why a render failed, with its place: the label of a source, and the Line and Col
// there, from 1, Col in bytes. Line is 0 for an error at no place, such as an argument a render
// was not given. Limit is the limit that stopped the render, whose name is then Message, or "" if
// something else did.
type RenderError struct {
	Label     string
	Line, Col uint32
	Message   string
	Limit     laze.Limit
}

// Unwrap returns e.Limit, or nil if the render went past none.
func (e *RenderError) Unwrap() error {
	if e.Limit == "" {
		return nil
	}
	return e.Limit
}

func (e *RenderError) Error() string {
	if e.Line == 0 {
		return e.Message
	}
	return e.Label + ":" + strconv.FormatUint(uint64(e.Line), 10) + ":" + strconv.FormatUint(uint64(e.Col), 10) + ": " + e.Message
}
