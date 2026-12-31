package lazeprogram

import (
	"fmt"
	"math"
	"slices"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/offsets"
	"laze.build/laze/internal/program"
)

// Version is the version of the programs that this package runs: of the instruction set, its operands and costs, and
// of lowering (laze spec/program.md Program).
const Version = 1

// maxPackages is the most packages that Load loads, as many as a resolve loads.
const maxPackages = 4096

// noNode is no node, for one with no base or payload, no func, for one without a check, and no package, for a set.
const noNode = ^uint32(0)

// Packages are loaded packages, with all that they import. The rules and the template sets that come from them share
// what a load reads, so a program loads its packages once. Packages are safe for concurrent use.
type Packages struct {
	linked []*laze.Linked
	byHash map[string]uint32 // the index of each package by its hash
	first  []uint32          // the id of node 0 of each package
	// nodes are the layout nodes of the packages, one package after the other. The index of a node is its id
	// (laze spec/program.md Program).
	nodes    []node
	programs []bound // the program of each package
	sizes    sizes   // the largest of the programs' sizes
}

// node is a layout node, read once. The nodes that it names, but base, are data nodes: each is the end of a chain of
// aliases, refinements and imports. A node that is not a data node has only its data, base, owner and check.
type node struct {
	fields []field  // the fields of a record or tuple
	cases  []uint32 // the payload of each case of a variant or result, or noNode
	names  []slot   // the name of each case of a variant, result or enum, or of flags, as rules and templates see it
	kind   layout.NodeKind
	load   program.Load // how a value of it is read
	disc   uint8        // the bytes of its discriminant, 1 to 4, if its kind has one
	loadTy uint32       // the node that load takes: the element of a list or map, else its own
	size   uint32
	align  uint32 // also the offset of its payload, if it is an option, variant or result
	length uint32 // the length of a fixed list, or the number of cases of a variant, result or enum, or of flags
	elem   uint32 // the element of a list or map, or the payload of an option or box
	data   uint32 // the data node that it names, or its own id
	base   uint32 // the node that it is an alias, a refinement or an import of, or noNode
	owner  uint32 // its package
	check  uint32 // the func of its check in the program of its package, or noNode
}

type field struct{ node, offset uint32 }

// bound is a program whose tables are read, with the ids of the nodes that it names.
type bound struct {
	view    program.Program
	mem     []byte   // its arena
	space   uint64   // the string space of its arena
	links   []uint32 // the package that each link numbers, from 1, and its own at 0
	types   []uint32 // data nodes, which the compiler gives
	funcs   []fn
	consts  []slot
	sites   []site
	regexes []regex
	checks  []check
	rules   []rule
	hosts   []signature // the funcs that a set calls
	sizes   sizes
}

// check is a check that code calls: the package whose program it is in, its func, and the node of the value that it
// checks, with its size.
type check struct{ k, fn, node, size uint32 }

// rule is a rule that code runs: its id and message, its func, and its constant args.
type rule struct {
	id, message laze.String
	fn          uint32
	args        []slot
}

// fn is a func. Its code is a part of the words of its program.
type fn struct {
	code                  []uint32
	params, locals, stack uint32
}

// site is a static select: a field of an object, by its index, or the key of a map, the index name in
// the program's consts. The field of a record is at offset, and load reads it with node loadTy.
// load is none for the field of another object.
type site struct {
	field, name, offset, loadTy uint32
	load                        program.Load
}

type regex struct {
	start        uint32
	code, ranges []uint32
}

// signature is how a member of an interface is called: its params before its sinks, how many it has with them, and its
// result, whose node is noNode for a func that renders.
type signature struct {
	params []param
	total  uint32
	result param
}

// param is the node of a param or a result, and how it passes.
type param struct {
	node uint32
	pass laze.Pass
}

// sizes are the largest func stack, func locals and regex program of a program, which size a run.
type sizes struct{ stack, locals, regex uint32 }

func (l sizes) max(o sizes) sizes {
	return sizes{max(l.stack, o.stack), max(l.locals, o.locals), max(l.regex, o.regex)}
}

// Load loads packages with all that they import, each once. It fails if the program of one is of another version, as in
// a file that an older laze wrote, or names a package that is not among them.
//
//	packages, err := lazeprogram.Load(&shop.Compiled)
func Load(packages ...*laze.Linked) (*Packages, error) {
	p := &Packages{byHash: map[string]uint32{}}
	count := uint64(0)
	for queue := slices.Clone(packages); len(queue) > 0; queue = queue[1:] {
		l := queue[0]
		if _, ok := p.byHash[l.Hash]; ok {
			continue
		}
		if err := readable(program.Program{VIEW: l.Program}, l.Package()); err != nil {
			return nil, err
		}
		p.byHash[l.Hash] = uint32(len(p.linked))
		p.linked = append(p.linked, l)
		p.first = append(p.first, uint32(count))
		count += uint64((*offsets.Nodes)(l.Nodes()).Len())
		if len(p.linked) > maxPackages || count > math.MaxUint32 {
			return nil, fmt.Errorf("lazeprogram: more than %d packages, or 2^32 - 1 types in them, at %s", maxPackages, l.Package())
		}
		queue = append(queue, l.Imports...)
	}
	p.nodes = make([]node, count)
	for k, l := range p.linked {
		p.readBases(uint32(k), l)
	}
	for g := range p.nodes {
		// Each node on the chain takes its end, so that a long chain is followed once.
		end := uint32(g)
		for p.nodes[end].data != end {
			end = p.nodes[end].data
		}
		for at := uint32(g); at != end; {
			next := p.nodes[at].data
			p.nodes[at].data = end
			at = next
		}
	}
	for k, l := range p.linked {
		p.readShapes(uint32(k), l)
	}
	for k, l := range p.linked {
		view := program.Program{VIEW: l.Program}
		b, err := p.bind(view, uint32(k), l.Package())
		if err != nil {
			return nil, err
		}
		for i, n := range view.Nodes().All() {
			if at := &p.nodes[p.first[k]+i]; at.kind != layout.NodeKindList {
				at.names = b.consts[n.Names():][:at.length]
			}
		}
		p.programs = append(p.programs, b)
		p.sizes = p.sizes.max(b.sizes)
	}
	return p, nil
}

// readable returns an error if the program of what is of another version.
func readable(p program.Program, what string) error {
	if v := p.Version(); v != Version {
		return fmt.Errorf("lazeprogram: the program of %s is of version %d, and this runtime reads version %d: compile it again, with a laze that writes version %d", what, v, Version, Version)
	}
	return nil
}

// readBases reads what each node of l, package k, is based on, and its check.
func (p *Packages) readBases(k uint32, l *laze.Linked) {
	nodes, checks := (*offsets.Nodes)(l.Nodes()), program.Program{VIEW: l.Program}.Nodes()
	for i := range nodes.Len() {
		g := p.first[k] + i
		at := &p.nodes[g]
		at.data, at.base, at.owner, at.check = g, noNode, k, noNode
		if f, ok := checks.At(i).Check().Get(); ok {
			at.check = f
		}
		n := nodes.At(i)
		if !n.IsRef() {
			continue
		}
		at.base = p.first[k] + n.Target()
		if from, decl, ok := n.Import(); ok {
			at.base = p.first[p.byHash[l.Imports[from].Hash]] + decl
		}
		at.data = at.base
	}
}

// readShapes reads the data nodes of l, package k.
func (p *Packages) readShapes(k uint32, l *laze.Linked) {
	nodes := (*offsets.Nodes)(l.Nodes())
	own := p.nodes[p.first[k]:]
	for i := range nodes.Len() {
		n, at := nodes.At(i), &own[i]
		if n.IsRef() {
			continue
		}
		at.kind, at.size, at.align = layout.NodeKind(n.Kind()), n.Size(), n.Align()
		at.load, at.loadTy = program.LoadObject, at.data
		if n.HasElem() {
			at.elem, at.length, at.disc = own[n.Elem()].data, n.Len(), 1
		}
		switch at.kind {
		case layout.NodeKindRecord, layout.NodeKindTuple:
			at.fields = make([]field, n.FieldCount())
			for j := range at.fields {
				offset, t := nodes.Field(i, uint32(j))
				at.fields[j] = field{own[t].data, offset}
			}
		case layout.NodeKindVariant, layout.NodeKindResult:
			at.length, at.disc = n.CaseCount(), uint8(n.DiscSize())
			at.cases = make([]uint32, at.length)
			for j := range at.cases {
				at.cases[j] = noNode
				if t, ok := nodes.Case(i, uint32(j)); ok {
					at.cases[j] = own[t].data
				}
			}
		case layout.NodeKindEnum:
			at.length, at.disc, at.load = n.Labels(), uint8(at.size), program.LoadGeneral
		case layout.NodeKindFlags:
			at.length = n.Labels()
		case layout.NodeKindOption, layout.NodeKindBox:
			at.load = program.LoadGeneral
		case layout.NodeKindMap:
			at.load, at.loadTy = program.LoadMap, at.elem
		case layout.NodeKindList:
			at.load = program.LoadGeneral
			if at.length == 0 {
				at.load, at.loadTy = program.LoadList, at.elem
			}
		case layout.NodeKindTrusted:
			at.load = program.LoadString
		default:
			if at.kind <= layout.NodeKindString {
				// The scalars' loads and kinds are in one order.
				at.load = program.LoadBool + program.Load(at.kind)
			}
		}
	}
}

// bind reads the tables of view, the program of what: of package k, or of a set if k is noNode, whose string space is
// after those of the packages.
func (p *Packages) bind(view program.Program, k uint32, what string) (bound, error) {
	b := bound{
		view:  view,
		mem:   view.VIEW.Arena.Bytes(),
		space: spaceProgram + uint64(min(k, uint32(len(p.linked)))),
		links: []uint32{k},
	}
	for _, h := range view.Links().All() {
		l, ok := p.byHash[h.String()]
		if !ok {
			return bound{}, fmt.Errorf("lazeprogram: the program of %s names the package %s, which is not loaded: load the packages that it was compiled with, or if one changed, compile it again", what, h)
		}
		b.links = append(b.links, l)
	}
	id := func(t program.TypeRef) uint32 { return p.first[b.links[t.Link()]] + t.Node() }
	for _, t := range view.Types().All() {
		b.types = append(b.types, id(t))
	}
	for _, t := range view.Checks().All() {
		n := &p.nodes[id(t)]
		if n.check == noNode {
			panic("lazeprogram: a call of a check that no node has")
		}
		b.checks = append(b.checks, check{n.owner, n.check, n.data, p.nodes[n.data].size})
	}
	for _, f := range view.Funcs().All() {
		b.funcs = append(b.funcs, fn{words(f.Code()), f.Params(), f.Locals(), f.Stack()})
	}
	for _, c := range view.Consts().All() {
		b.consts = append(b.consts, constant(c, b.space))
	}
	for _, s := range view.Selects().All() {
		st := site{field: s.Field(), offset: s.Offset(), load: program.Load(s.Load()), name: s.Name()}
		switch st.load {
		case program.LoadGeneral, program.LoadList, program.LoadMap, program.LoadObject:
			st.loadTy = b.types[s.Load()>>8]
		}
		b.sites = append(b.sites, st)
	}
	for _, r := range view.Regexes().All() {
		b.regexes = append(b.regexes, regex{r.Start(), words(r.Code()), words(r.Ranges())})
	}
	for _, r := range view.Rules().All() {
		x := rule{id: r.Id(), message: r.Message(), fn: r.Func()}
		for _, c := range r.Args().All() {
			x.args = append(x.args, b.consts[c])
		}
		b.rules = append(b.rules, x)
	}
	l := view.Sizes()
	b.sizes = sizes{l.Stack(), l.Locals(), l.Regex()}
	return b, nil
}

// words returns the words of l, read once, as a read of one from its arena's bytes costs more each time.
func words(l program.Uint32List) []uint32 {
	out := make([]uint32, 0, l.Len())
	for _, w := range l.All() {
		out = append(out, w)
	}
	return out
}

// constant returns constant c of a program whose arena is string space s.
func constant(c program.Constant, s uint64) slot {
	switch c.CASE() {
	case program.ConstantCaseBool:
		v, _ := c.Bool()
		return boolSlot(v)
	case program.ConstantCaseInt:
		v, _ := c.Int()
		return intSlot(v)
	case program.ConstantCaseUint:
		v, _ := c.Uint()
		return uintSlot(v)
	case program.ConstantCaseDouble:
		v, _ := c.Double()
		return doubleSlot(v)
	case program.ConstantCaseString:
		v, _ := c.String()
		return strSlot(s, v.Offset(), v.Len())
	}
	panic("lazeprogram: a constant of no case")
}

// id returns the id of t, a type of a loaded package.
func (p *Packages) id(t laze.Type) uint32 {
	k, ok := p.byHash[t.Linked.Hash]
	if !ok {
		panic("lazeprogram: a type of a package that is not loaded")
	}
	return p.first[k] + t.Index
}

// typeOf returns the type of node g.
func (p *Packages) typeOf(g uint32) laze.Type {
	k := p.nodes[g].owner
	return laze.Type{Linked: p.linked[k], Index: g - p.first[k]}
}

// signature returns that of member i of x, an interface of a loaded package.
func (p *Packages) signature(x laze.Interface, i uint32) signature {
	of := func(t laze.Type) param { return param{p.nodes[p.id(t)].data, t.Pass()} }
	s := signature{total: x.Params(i), result: param{node: noNode}}
	for j := range s.total {
		t := x.ParamType(i, j)
		if t.Pass() == laze.PassSink {
			break
		}
		s.params = append(s.params, of(t))
	}
	if t, ok := x.MemberType(i); ok {
		s.result = of(t)
	}
	return s
}
