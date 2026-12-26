package lazeprogram

import (
	"encoding/binary"
	"iter"
	"strconv"
	"unicode/utf8"

	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/layout"
	meta "laze.build/laze/internal/schema"
)

// Rules are the rules of a type and of the types inside it, as the check funcs of their schemas'
// programs run them. They are never written after NewRules, so goroutines may share them.
type Rules struct {
	b    *bundles
	id   uint32 // the type's global id
	root *check // its check, or nil for a type whose values can't break a rule
	plan plan   // the layout of a check's memory
}

// maxChecks is the most frames of a check: two for each level a value nests (laze spec/layout.md
// Validation), as a map's entry takes one without a level of its own, the root's, and a rule's.
const maxChecks = 2*64 + 2

// NewRules returns the rules of t, from the programs of its schema and of everything it imports.
// It fails with a *LoadError if one of those programs is of another version, as in a file that an
// older laze gen wrote, or links a schema that is not among them.
func NewRules(t laze.Type) (*Rules, error) {
	b, err := loadBundles(t.Linked)
	if err != nil {
		return nil, err
	}
	r := &Rules{b: b, id: b.id(t)}
	// A type without rules of its own takes the check of the type it is based on.
	for g := r.id; g != noNode; g = b.nodes[g].base {
		if n := &b.nodes[g]; n.check != noNode {
			r.root = &check{k: n.owner, fn: n.check, node: b.data[g]}
			break
		}
	}
	var need [regions]int
	need[regChecks] = 16 * checkCells * maxChecks
	r.plan = runPlan(b.sizes, 0, need, [regions]int{})
	return r, nil
}

// Violation is a rule a value broke, as a check yields it.
//
// Rule and Message are views of the program of the rules' schema, so they stay valid for as long
// as the Rules. The path is read from the check in progress in the work arena, so Path and
// AppendPath are valid only until the loop that yielded the Violation advances.
type Violation struct {
	Rule, Message laze.String // the rule's id, and its message, else its id
	// EvalError reports that the rule's expression failed to evaluate, rather than giving false.
	// The message is still the rule's own. The spec reports such a violation with the message
	// eval_error (laze spec/rules.md Checking).
	EvalError bool
	b         *bundles
	trail     []byte // the frames from the checked value to the value whose rule this is
	mem       []byte
}

// Path returns the RFC 6901 pointer of the value in the checked value's JSON, such as
// "/manager/tags/1", or "" for the checked value itself (laze spec/rules.md Paths). It allocates
// the string it returns.
func (v Violation) Path() string {
	var buf [128]byte
	return string(v.AppendPath(buf[:0]))
}

// AppendPath appends the path that Path returns to dst and returns the extended slice. It
// allocates only if dst has no room.
func (v Violation) AppendPath(dst []byte) []byte { return v.b.appendPath(dst, v.trail, v.mem) }

// CheckError is a check stopped at a limit (laze spec/rules.md Cost): laze.CostLimit when it ran out
// of steps, and laze.MemoryLimit when a rule built more bytes than it may. Path is the RFC 6901
// pointer of the value whose rule was running.
type CheckError struct {
	Path  string
	Limit laze.Limit
}

func (e *CheckError) Error() string { return string(e.Limit) + " at " + strconv.Quote(e.Path) }

// Unwrap returns e.Limit.
func (e *CheckError) Unwrap() error { return e.Limit }

// CheckOptions are the options of a check. The zero value is what Rules.Check uses.
type CheckOptions struct {
	// Limits, if not nil, are the check's limits: Steps for the whole of it, and Bytes for each rule.
	// Else they are laze.UntrustedLimits of the bytes of the value's regions.
	Limits *laze.Limits
	// Spent, if not nil, is set when the check ends: its steps, and the most bytes one rule built.
	Spent *laze.Spent
}

// Check is CheckOptions{}.Check(r, work, v).
func (r *Rules) Check(work *laze.Arena, v laze.Value) iter.Seq2[Violation, error] {
	return CheckOptions{}.Check(r, work, v)
}

// Check returns an iterator over the violations of v, a value of the rules' type, checked in the
// work arena work:
//
//	for v, err := range rules.Check(&work, value) {
//		if err != nil {
//			return err
//		}
//		use(v.Path(), v.Rule, v.Message)
//	}
//
// It validates v first, in full. A *laze.ValidateError means the bytes aren't a valid value, so no
// rule ran. Then, as the loop advances, it runs the rules of v's type and of the values inside it
// and yields each violation, in pre-order depth first (laze spec/rules.md Checking). Breaking out of
// the loop stops the check, and the rules left do not run. A *CheckError means the check went past
// o.Limits, which are at least 2^20 steps and bytes if nil. laze.ErrTooLarge means work can't
// hold what the check needs, which says nothing about v. An error is always the last item, after
// the violations found before it. Each violation costs a step per byte of its path, whether or not
// the loop reads it.
//
// The check uses only the free space of work, and leaves its values and top as they were. It
// allocates only to grow work, so a check in an arena that has checked a value as large allocates
// nothing but the path of a *CheckError. Keep a work arena apart from the arenas that hold values,
// one for each goroutine. It panics if v is not of the rules' type.
func (o CheckOptions) Check(r *Rules, work *laze.Arena, v laze.Value) iter.Seq2[Violation, error] {
	return func(yield func(Violation, error) bool) {
		if v.Type.Linked.Hash != r.b.linked[0].Hash || r.b.base[0]+v.Type.Index != r.id {
			panic("lazeprogram: a value of another type than the rules'")
		}
		n, err := laze.Validate(work, v)
		if err != nil {
			yield(Violation{}, err)
			return
		}
		st := begin(work)
		defer st.end(work)
		m := &st.m
		m.r = run{b: r.b}
		m.r.arenas[0], m.r.mems[0] = v.View.Arena, v.View.Arena.Bytes()
		limits := laze.UntrustedLimits(n)
		if o.Limits != nil {
			limits = *o.Limits
		}
		w := (*arena.Arena)(work)
		if m.relay(w, &r.plan) {
			m.limit(limits)
			m.stop = stopNone
			m.setUsed(regRegex, 16*m.regs[regRegex].cap)
		} else if m.ready(w, &r.plan, limits) {
			m.laid = &r.plan
		}
		ok := m.stop == stopNone && r.run(m, v.View.Offset, yield)
		if o.Spent != nil {
			*o.Spent = m.spent()
		}
		switch {
		case ok:
		case m.stop == stopArena:
			yield(Violation{}, laze.ErrTooLarge)
		case m.stop != stopRefused:
			yield(Violation{}, &CheckError{string(r.b.appendPath(nil, m.trail(), m.r.mems[0])), m.limited()})
		}
	}
}

// run runs the check of the value at off in m. It reports false with m.stop at a limit, the frames those
// of the rule's path, or stopRefused if yield returned false.
func (r *Rules) run(m *machine, off uint32, yield func(Violation, error) bool) bool {
	if r.root == nil {
		return true
	}
	m.r.p = &r.b.programs[r.root.k]
	c := m.pushCheck(0, 0)
	clear(c[:])
	c.put(checkK, r.root.k)
	c.put(checkNode, r.root.node)
	c.put(checkOff, off)
	c.put(checkAt, off)
	sp, pc := m.enter(r.root.fn, 0)
	if pc < 0 {
		return false
	}
	for {
		switch m.exec(sp, pc) {
		case exitDone:
			return true
		case exitStop:
			return false
		}
		q := &m.paused
		x := &m.r.p.rules[q.rule]
		if !yield(Violation{x.id, x.message, q.failed, r.b, m.trail(), m.r.mems[0]}, nil) {
			m.stop = stopRefused
			return false
		}
		sp, pc = q.sp, q.pc
	}
}

// checkFrame is a frame of a check on regChecks: where its caller goes on, the bundle whose program
// runs in it, and its value with the step to it (laze spec/program.md Checks). A rule's frame has no
// value of its own. Its fields are 4 bytes each, at the offsets below.
type checkFrame [16 * checkCells]byte

// checkCells is the cells of a checkFrame.
const checkCells = 3

const (
	checkFn   = 0
	checkPc   = 4
	checkBase = 8
	checkSp   = 12
	checkK    = 16 // the bundle
	// checkNode and checkOff are the value's data node and offset. An option's payload or a box's
	// target replaces them.
	checkNode = 20
	checkOff  = 24
	checkStep = 28 // the step to the value, one of the steps below with an index in its low bits
	checkAt   = 32 // the value's offset when the frame was made, where a key step reads its key
	checkNext = 36 // the next element or entry that each checks, or in a rule's frame the rule
	checkRead = 40 // 1 if local 0 holds the value, else 0
)

func (f *checkFrame) get(at int) uint32    { return binary.LittleEndian.Uint32(f[at:]) }
func (f *checkFrame) put(at int, x uint32) { binary.LittleEndian.PutUint32(f[at:], x) }

// These are the steps from a value to a value inside it, in bits 29 to 31 of checkFrame.step (laze
// spec/rules.md Paths). Bits 0 to 28 are the index of a field, item, case or element.
const (
	stepSame      = iota << 29 // no step
	stepField                  // a record's field, by its JSON name
	stepIndex                  // an item of a tuple or an element of a list, by its index
	stepCase                   // a case, by its JSON name
	stepKey                    // an entry of a map, by its key
	stepRule                   // the frame of a rule's func
	stepIndexBits = 1<<29 - 1
)

// pushCheck pushes a frame, whose plan reserves the room for every frame of a check, that returns to pc
// and sp in the func running. Its other fields are the caller's to set.
func (m *machine) pushCheck(pc, sp uint32) *checkFrame {
	m.setUsed(regChecks, m.regs[regChecks].used+16*checkCells)
	f := m.topCheck()
	f.put(checkFn, m.fn)
	f.put(checkPc, pc)
	f.put(checkBase, uint32(m.locals))
	f.put(checkSp, sp)
	return f
}

// enterCheck runs check c of the value at off, step from the value being checked, in a new frame that
// returns to sp and pc, as a handler does.
func (m *machine) enterCheck(c *check, off, step uint32, sp, pc int) (int, int) {
	f := m.pushCheck(uint32(pc), uint32(sp))
	f.put(checkStep, step)
	f.put(checkAt, off)
	f.put(checkNext, 0)
	f.put(checkRead, 0)
	f.put(checkK, c.k)
	f.put(checkNode, c.node)
	f.put(checkOff, off)
	m.r.p = &m.r.b.programs[c.k]
	return m.enter(c.fn, sp)
}

// replaceCheck runs check c of the value at off in f, the frame of the value being checked, as a handler
// does. The value at off has less somes fewer.
func (m *machine) replaceCheck(f *checkFrame, c *check, off uint32, less uint16) (int, int) {
	f.put(checkK, c.k)
	f.put(checkNode, c.node)
	f.put(checkOff, off)
	if f.get(checkRead) != 0 {
		this := m.get(m.locals)
		m.set(m.locals, this.withSomes(this.somes()-less))
	}
	m.r.p = &m.r.b.programs[c.k]
	return m.enter(c.fn, m.locals)
}

// leave goes back to the func that f returns to, and returns the stack pointer and pc there.
func (m *machine) leave(f *checkFrame) (sp, pc int) {
	m.resume(f.get(checkFn), f.get(checkBase))
	return int(f.get(checkSp)), int(f.get(checkPc))
}

// topCheck returns the innermost frame of a check, until the regions move.
func (m *machine) topCheck() *checkFrame {
	g := &m.regs[regChecks]
	return (*checkFrame)(m.buf[16*g.at+g.used-16*checkCells:])
}

// checkBelow returns the frame below topCheck's, until the regions move.
func (m *machine) checkBelow() *checkFrame {
	g := &m.regs[regChecks]
	return (*checkFrame)(m.buf[16*g.at+g.used-2*16*checkCells:])
}

// nextElement makes c, the frame of an element or entry of the list or map of f, the frame of the next
// one, whose check is x. It reports false if there is none.
func (m *machine) nextElement(f, c *checkFrame, x *check) bool {
	ptr, count := span(&m.r.b.nodes[f.get(checkNode)], m.r.mems[0], f.get(checkOff))
	i := f.get(checkNext)
	if i == count {
		return false
	}
	f.put(checkNext, i+1)
	off := ptr + i*x.size
	if step := c.get(checkStep); step&^stepIndexBits == stepIndex {
		c.put(checkStep, stepIndex|i)
	}
	c.put(checkK, x.k)
	c.put(checkNode, x.node)
	c.put(checkOff, off)
	c.put(checkAt, off)
	c.put(checkNext, 0)
	c.put(checkRead, 0)
	return true
}

// trail returns the bytes of the frames of a check.
func (m *machine) trail() []byte {
	g := m.regs[regChecks]
	return m.buf[16*g.at : 16*g.at+g.used]
}

// token returns what the step of f, a frame below above, adds to a path after a /, unescaped, or false if
// it adds nothing. A field of a map's entry adds nothing, as the entry's key did.
func (b *bundles) token(above, f *checkFrame, mem []byte, buf *[21]byte) ([]byte, bool) {
	if above.get(checkStep)&^stepIndexBits == stepKey {
		return nil, false
	}
	step, node := f.get(checkStep), above.get(checkNode)
	i := step & stepIndexBits
	switch step &^ stepIndexBits {
	case stepField:
		x, _ := meta.ExprOf(b.typeOf(node))
		r, _ := x.Record()
		field := r.Fields().At(i)
		name, ok := meta.Type(field.Type()).FieldJSON()
		if !ok {
			name = field.Name()
		}
		return name.Bytes(), name.CompareString(meta.JSONRest) != 0
	case stepIndex:
		return strconv.AppendUint(buf[:0], uint64(i), 10), true
	case stepCase:
		if b.nodes[node].kind == layout.NodeKindResult {
			return append(buf[:0], [2]string{"ok", "error"}[i]...), true
		}
		x, _ := meta.ExprOf(b.typeOf(node))
		v, _ := x.Variant()
		c := v.Cases().At(i)
		if t, ok := c.Type().Get(); ok {
			if name, ok := t.FieldJSON(); ok {
				return name.Bytes(), true
			}
		}
		return c.Name().Bytes(), true
	case stepKey:
		return b.key(b.elem(node), f.get(checkAt), mem, buf), true
	}
	return nil, false
}

// key returns the text of the key of the entry of data node e at off: a string's bytes, or the decimal
// text of a number, or true or false.
func (b *bundles) key(e, off uint32, mem []byte, buf *[21]byte) []byte {
	unbox := func(t, off uint32) (uint32, uint32) {
		for ; b.nodes[t].kind == layout.NodeKindBox; t = b.elem(t) {
			off = u32At(mem, off)
		}
		return t, off
	}
	t, off := unbox(e, off)
	kt, ko := b.field(t, 0)
	kt, off = unbox(kt, off+ko)
	n := &b.nodes[kt]
	switch n.kind {
	case layout.NodeKindString:
		ptr, k := u32At(mem, off), u32At(mem, off+4)
		return mem[ptr : ptr+k]
	case layout.NodeKindBool:
		return strconv.AppendBool(buf[:0], mem[off] != 0)
	case layout.NodeKindChar:
		return utf8.AppendRune(buf[:0], rune(u32At(mem, off)))
	case layout.NodeKindS8, layout.NodeKindS16, layout.NodeKindS32, layout.NodeKindS64:
		shift := 64 - 8*n.size
		return strconv.AppendInt(buf[:0], int64(le(mem, off, n.size)<<shift)>>shift, 10)
	}
	return strconv.AppendUint(buf[:0], le(mem, off, n.size), 10)
}

// appendPath appends the RFC 6901 pointer that the frames of trail lead to.
func (b *bundles) appendPath(dst, trail, mem []byte) []byte {
	var buf [21]byte
	above := new(checkFrame)
	for ; len(trail) > 0; trail = trail[16*checkCells:] {
		f := (*checkFrame)(trail)
		token, ok := b.token(above, f, mem, &buf)
		above = f
		if !ok {
			continue
		}
		dst = append(dst, '/')
		for _, ch := range token {
			switch ch {
			case '~':
				dst = append(dst, "~0"...)
			case '/':
				dst = append(dst, "~1"...)
			default:
				dst = append(dst, ch)
			}
		}
	}
	return dst
}

// pathBytes returns the bytes of the path the check is at, before its ~ and / are escaped. It reads the
// length of each token and not its bytes, so it costs no more for a longer path.
func (m *machine) pathBytes() uint64 {
	var buf [21]byte
	above := new(checkFrame)
	var n uint64
	for trail := m.trail(); len(trail) > 0; trail = trail[16*checkCells:] {
		f := (*checkFrame)(trail)
		if token, ok := m.r.b.token(above, f, m.r.mems[0], &buf); ok {
			n += 1 + uint64(len(token))
		}
		above = f
	}
	return n
}
