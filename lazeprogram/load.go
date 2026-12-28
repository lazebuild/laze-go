package lazeprogram

import (
	"fmt"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/program"
)

// Version is the version of the programs NewRules and LoadSet read: of the instruction set, its
// operands and costs, and of lowering (spec/program.md Program).
const Version = 1

// maxBundles is the most schemas loadBundles loads, as many as a resolve loads.
const maxBundles = 4096

// noNode is no global id, for a node with no element, base or payload, and no func, for one without a
// check.
const noNode = ^uint32(0)

// LoadError is a schema that fails to load, with its program. Code is "version" when the program's
// version is Index, not Version. It is "link" when its links[Index] is the hash of no loaded
// schema. It is "too_many" when the schemas number more than 4096, or their nodes more than 2^32 -
// 1.
type LoadError struct {
	Code   string
	Linked *laze.Linked
	Index  uint32
}

func (e *LoadError) Error() string {
	switch e.Code {
	case "version":
		return fmt.Sprintf("lazeprogram: the program of %s is of version %d, and this runtime reads version %d: run laze gen on its schema again, with a laze that writes version %d", e.Linked.Hash, e.Index, Version, Version)
	case "link":
		link := program.Program{VIEW: e.Linked.Program}.Links().At(e.Index)
		return fmt.Sprintf("lazeprogram: the program of %s links the schema %s, which is not loaded: run laze gen again on its schema and on those it imports", e.Linked.Hash, link)
	}
	return fmt.Sprintf("lazeprogram: the schemas number more than %d, or their layout nodes more than 2^32 - 1, at %s", maxBundles, e.Linked.Hash)
}

// bundles are loaded schemas, each once, numbered from 0 in the order loadBundles first meets them.
// Each layout node has a global id, which is the count of nodes of the bundles before its own, plus
// its index (spec/program.md Program). bundles are not changed once loaded, so they are safe for
// concurrent use.
type bundles struct {
	linked []*laze.Linked
	base   []uint32 // the global id of each bundle's node 0
	byHash map[string]uint32

	nodes    []node   // each global id's layout node
	fields   []field  // the fields of every record and tuple, by node.fields
	cases    []uint32 // the payload of every case, a global id or noNode, by node.cases
	data     []uint32 // the data node each global id names, through aliases, refinements and stubs
	programs []bound  // each bundle's program, bound
	sizes    sizes    // the largest of the programs' sizes
}

// node is a layout node, read once at load. Its global ids are as they are, not dereferenced, but
// for loadTy.
type node struct {
	kind    layout.NodeKind
	load    program.Load // how a value of it is read, if it is a data node
	disc    uint8        // the bytes of its discriminant, 1 to 4, if its kind has one
	loadTy  uint32       // the data node load takes: the element of a list or map, else its own
	owner   uint32
	size    uint32
	align   uint32 // also the offset of its payload, if it is an option, variant or result
	length  uint32 // the length of a fixed list, or the number of cases of an enum or of flags
	elem    uint32
	base    uint32
	fields  uint32
	nfields uint32
	cases   uint32
	ncases  uint32
	names   uint32 // its first CEL name in its program's consts
	check   uint32 // the func of its check in its program, or noNode
}

type field struct{ ty, offset uint32 }

// bound is a program bound to the loaded bundles, its tables read once.
type bound struct {
	view    program.Program
	mem     []byte // its arena
	space   uint64 // the string space of its arena
	types   []uint32
	funcs   []fn
	consts  []slot
	sites   []site
	regexes []regex
	checks  []check
	rules   []rule
	hosts   []int // the number of values each host function takes, before its sinks
	sizes   sizes
}

// check is a check that code calls: the bundle whose program it is in, its func, and the data node
// of the value it checks, with its size.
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
// the program's consts. The field of a record is at offset, and load reads it with data node loadTy.
// load is none for the field of another object.
type site struct {
	field, name, offset, loadTy uint32
	load                        program.Load
}

type regex struct {
	start        uint32
	code, ranges []uint32
}

// sizes are the largest func stack, func locals and regex program of a program, which size a run.
type sizes struct{ stack, locals, regex uint32 }

func (l sizes) max(o sizes) sizes {
	return sizes{max(l.stack, o.stack), max(l.locals, o.locals), max(l.regex, o.regex)}
}

// loadBundles loads roots and the schemas they import, transitively, each once by hash, in the
// order a depth-first walk from the roots first meets them. It fails with a *LoadError for a program
// of another version or that links a schema not loaded, and trusts the rest, as laze.Linked says.
func loadBundles(roots ...*laze.Linked) (*bundles, error) {
	b := &bundles{byHash: map[string]uint32{}}
	var count uint64
	work := make([]*laze.Linked, 0, len(roots))
	for i := len(roots) - 1; i >= 0; i-- {
		work = append(work, roots[i])
	}
	for len(work) > 0 {
		l := work[len(work)-1]
		work = work[:len(work)-1]
		if _, ok := b.byHash[l.Hash]; ok {
			continue
		}
		if len(b.linked) == maxBundles {
			return nil, &LoadError{"too_many", l, 0}
		}
		b.byHash[l.Hash] = uint32(len(b.linked))
		b.linked = append(b.linked, l)
		b.base = append(b.base, uint32(count))
		if count += uint64(layout.Layout{VIEW: l.Layout}.Types().Len()); count > 1<<32-1 {
			return nil, &LoadError{"too_many", l, 0}
		}
		for i := len(l.Imports) - 1; i >= 0; i-- {
			work = append(work, l.Imports[i])
		}
	}
	links := make([][]uint32, len(b.linked))
	for k, l := range b.linked {
		p := program.Program{VIEW: l.Program}
		if v := p.Version(); v != Version {
			return nil, &LoadError{"version", l, v}
		}
		var missing uint32
		var ok bool
		if links[k], missing, ok = b.links(uint32(k), p); !ok {
			return nil, &LoadError{"link", l, missing}
		}
	}
	b.nodes = make([]node, 0, count)
	for k, l := range b.linked {
		b.addNodes(l, uint32(k))
	}
	b.data = b.dataNodes()
	for g := range b.nodes {
		n := &b.nodes[g]
		if b.data[g] != uint32(g) {
			continue
		}
		n.load, n.loadTy = program.LoadObject, uint32(g)
		switch {
		case n.kind <= layout.NodeKindString:
			// The scalars' loads and kinds are in one order.
			n.load = program.LoadBool + program.Load(n.kind)
		case n.kind == layout.NodeKindTrusted:
			n.load = program.LoadString
		case n.kind == layout.NodeKindMap:
			n.load, n.loadTy = program.LoadMap, b.elem(uint32(g))
		case n.kind == layout.NodeKindList && n.length == 0:
			n.load, n.loadTy = program.LoadList, b.elem(uint32(g))
		case n.kind == layout.NodeKindList || n.kind == layout.NodeKindEnum || n.kind == layout.NodeKindOption || n.kind == layout.NodeKindBox:
			n.load = program.LoadGeneral
		}
	}
	for k, l := range b.linked {
		for i, n := range (program.Program{VIEW: l.Program}).Nodes().All() {
			g := &b.nodes[b.base[k]+i]
			g.names, g.check = n.Names(), noNode
			if f, ok := n.Check().Get(); ok {
				g.check = f
			}
		}
	}
	b.programs = make([]bound, len(b.linked))
	for k, l := range b.linked {
		p := b.bind(program.Program{VIEW: l.Program}, links[k], uint32(k))
		b.programs[k] = p
		b.sizes = b.sizes.max(p.sizes)
	}
	return b, nil
}

// addNodes reads the layout nodes of l, bundle k.
func (b *bundles) addNodes(l *laze.Linked, k uint32) {
	base := b.base[k]
	for _, n := range (layout.Layout{VIEW: l.Layout}).Types().All() {
		g := node{
			kind:   n.Kind(),
			owner:  k,
			size:   n.Size(),
			align:  uint32(n.Align()),
			elem:   noNode,
			base:   noNode,
			fields: uint32(len(b.fields)),
			cases:  uint32(len(b.cases)),
		}
		switch x := n.Shape(); x.CASE() {
		case layout.NodeShapeCaseLabels:
			g.length, _ = x.Labels()
			g.disc = uint8(g.size)
		case layout.NodeShapeCaseElem:
			e, _ := x.Elem()
			g.elem, g.length, g.disc = base+e.Type(), e.Len(), 1
		case layout.NodeShapeCaseRecord:
			r, _ := x.Record()
			for _, f := range r.Fields().All() {
				b.fields = append(b.fields, field{base + f.Type(), f.Offset()})
			}
			g.nfields = uint32(len(b.fields)) - g.fields
		case layout.NodeShapeCaseVariant:
			v, _ := x.Variant()
			g.disc = v.DiscSize()
			for _, c := range v.Cases().All() {
				t := noNode
				if p, ok := c.Get(); ok {
					t = base + p
				}
				b.cases = append(b.cases, t)
			}
			g.ncases = uint32(len(b.cases)) - g.cases
		case layout.NodeShapeCaseBase:
			r, _ := x.Base()
			switch r.CASE() {
			case layout.NodeBaseCaseAlias:
				to, _ := r.Alias()
				g.base = base + to
			case layout.NodeBaseCaseRefines:
				to, _ := r.Refines()
				g.base = base + to
			default:
				p, _ := r.Import()
				imp := l.Imports[p.From()]
				g.base = b.base[b.byHash[imp.Hash]] + p.Decl()
			}
		}
		b.nodes = append(b.nodes, g)
	}
}

// dataNodes returns the data node each global id names: the end of its base chain. Each chain is
// followed once. An id met on it takes the end found.
func (b *bundles) dataNodes() []uint32 {
	out := make([]uint32, len(b.nodes))
	for i := range out {
		out[i] = noNode
	}
	var path []uint32
	for g := range out {
		u := uint32(g)
		for out[u] == noNode {
			path = append(path, u)
			if to := b.nodes[u].base; to != noNode {
				u = to
			} else {
				out[u] = u
			}
		}
		for _, p := range path {
			out[p] = out[u]
		}
		path = path[:0]
	}
	return out
}

// sameLayout reports whether global ids g and h have one layout: they are one type, or declarations
// of one layout hash. Two types without a name are never assignable, and have no hash.
func (b *bundles) sameLayout(g, h uint32) bool {
	hash := func(g uint32) []byte {
		k := b.nodes[g].owner
		hashes := layout.Layout{VIEW: b.linked[k].Layout}.Hashes()
		if g-b.base[k] >= hashes.Len() {
			return nil
		}
		v := hashes.At(g - b.base[k]).VIEW
		return v.Arena.Bytes()[v.Offset : v.Offset+32]
	}
	x := hash(g)
	return g == h || x != nil && string(x) == string(hash(h))
}

// typeOf returns the type global id g numbers.
func (b *bundles) typeOf(g uint32) laze.Type {
	k := b.nodes[g].owner
	return laze.Type{Linked: b.linked[k], Index: g - b.base[k]}
}

// links returns the bundle each link of program p numbers, from 1, with 0 for p's own: bundle k, or none
// when k is noNode. ok is false if a schema p links is not loaded, and missing is the index of its
// link.
func (b *bundles) links(k uint32, p program.Program) (links []uint32, missing uint32, ok bool) {
	hashes := p.Links()
	links = make([]uint32, hashes.Len()+1)
	links[0] = k
	for i, h := range hashes.All() {
		if links[i+1], ok = b.byHash[h.String()]; !ok {
			return nil, i, false
		}
	}
	return links, 0, true
}

// bind reads the tables of program p, bundle k's or of no bundle when k is noNode, whose links are the
// bundles links.
func (b *bundles) bind(p program.Program, links []uint32, k uint32) bound {
	space := spaceProgram + uint64(k)
	if k == noNode {
		space = spaceProgram + uint64(len(b.linked))
	}
	out := bound{
		view:    p,
		mem:     p.VIEW.Arena.Bytes(),
		space:   space,
		types:   make([]uint32, 0, p.Types().Len()),
		funcs:   make([]fn, 0, p.Funcs().Len()),
		consts:  make([]slot, 0, p.Consts().Len()),
		sites:   make([]site, 0, p.Selects().Len()),
		regexes: make([]regex, 0, p.Regexes().Len()),
		checks:  make([]check, 0, p.Checks().Len()),
		rules:   make([]rule, 0, p.Rules().Len()),
	}
	id := func(t program.TypeRef) uint32 { return b.base[links[t.Link()]] + t.Node() }
	for _, t := range p.Types().All() {
		out.types = append(out.types, b.data[id(t)])
	}
	for _, t := range p.Checks().All() {
		n := &b.nodes[id(t)]
		if n.check == noNode {
			panic("lazeprogram: a call of a check that no node has")
		}
		d := b.data[id(t)]
		out.checks = append(out.checks, check{n.owner, n.check, d, b.nodes[d].size})
	}
	n := uint32(0)
	for _, f := range p.Funcs().All() {
		n += f.Code().Len()
	}
	// The words of every func, read once, as a fetch from the arena's bytes costs more at each instruction.
	words := make([]uint32, 0, n)
	for _, f := range p.Funcs().All() {
		start := len(words)
		for _, w := range f.Code().All() {
			words = append(words, w)
		}
		out.funcs = append(out.funcs, fn{words[start:], f.Params(), f.Locals(), f.Stack()})
	}
	for _, c := range p.Consts().All() {
		out.consts = append(out.consts, constant(c, space))
	}
	for _, s := range p.Selects().All() {
		st := site{field: s.Field(), offset: s.Offset(), load: program.Load(s.Load()), name: s.Name()}
		switch st.load {
		case program.LoadGeneral, program.LoadList, program.LoadMap, program.LoadObject:
			st.loadTy = out.types[s.Load()>>8]
		}
		out.sites = append(out.sites, st)
	}
	for _, r := range p.Regexes().All() {
		re := regex{start: r.Start()}
		for _, w := range r.Code().All() {
			re.code = append(re.code, w)
		}
		for _, w := range r.Ranges().All() {
			re.ranges = append(re.ranges, w)
		}
		out.regexes = append(out.regexes, re)
	}
	for _, r := range p.Rules().All() {
		x := rule{id: r.Id(), message: r.Message(), fn: r.Func()}
		for _, c := range r.Args().All() {
			x.args = append(x.args, out.consts[c])
		}
		out.rules = append(out.rules, x)
	}
	l := p.Sizes()
	out.sizes = sizes{l.Stack(), l.Locals(), l.Regex()}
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

// id returns the global id of t, a type of a loaded bundle.
func (b *bundles) id(t laze.Type) uint32 {
	k, ok := b.byHash[t.Linked.Hash]
	if !ok {
		panic("lazeprogram: a type of a schema not loaded")
	}
	return b.base[k] + t.Index
}

// name returns CEL name i of data node g, a string in its bundle's program arena.
func (b *bundles) name(g, i uint32) slot {
	n := &b.nodes[g]
	return b.programs[n.owner].consts[n.names+i]
}

// field returns the data node of field i of record or tuple g, and its offset.
func (b *bundles) field(g, i uint32) (uint32, uint32) {
	f := b.fields[b.nodes[g].fields+i]
	return b.data[f.ty], f.offset
}

// caseOf returns the data node of case i's payload of g, or noNode if it has none.
func (b *bundles) caseOf(g, i uint32) uint32 {
	n := &b.nodes[g]
	if i >= n.ncases {
		return noNode
	}
	c := b.cases[n.cases+i]
	if c == noNode {
		return noNode
	}
	return b.data[c]
}

// elem returns the data node of the element of a list or map, or the payload of an option or box.
func (b *bundles) elem(g uint32) uint32 { return b.data[b.nodes[g].elem] }
