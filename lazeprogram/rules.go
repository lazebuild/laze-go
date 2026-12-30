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
}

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
	return r, nil
}

// Violation is a rule a value broke, as a check yields it.
//
// Rule and Message are views of the program of the rules' schema, so they stay valid for as long
// as the Rules. The path is read from the check in progress in its arena, so Path and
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

// CheckError is a check that ran out of steps (laze spec/rules.md Cost). Path is the RFC 6901 pointer of the
// value whose rule was running. It unwraps to laze.ErrCostLimit.
type CheckError struct{ Path string }

func (e *CheckError) Error() string { return e.Unwrap().Error() + " at " + strconv.Quote(e.Path) }

func (e *CheckError) Unwrap() error { return laze.ErrCostLimit }

// Check returns an iterator over the violations of v, a value of the rules' type or of a type that it is based on:
//
//	for v, err := range rules.Check(a, value) {
//		if err != nil {
//			return err
//		}
//		use(v.Path(), v.Rule, v.Message)
//	}
//
// It validates v first, in full. A *laze.ValidateError means the bytes aren't a valid value, so no
// rule ran. Then, as the loop advances, it runs the rules of v's type and of the values inside it
// and yields each violation, in pre-order depth first (laze spec/rules.md Checking). Breaking out of
// the loop stops the check, and the rules left do not run.
//
// The check works in a, which may be v's arena, and takes its steps from it. A *CheckError means that a
// has none left, and laze.ErrTooLarge that a has no room for what the check needs, which says nothing about
// v. A sink that fails in the loop ends the check with its error, unless the loop breaks. An error is always
// the last item, after the violations found before it. Each violation costs a step per byte of its path,
// whether or not the loop reads it.
//
// A check needs some hundred bytes of a, 48 more for each value that the one it checks is in, and room for the
// strings and lists that a rule builds, until the rule ends.
//
// The loop may use a too. What it adds stays if the check ends without an error, or the loop breaks. Truncate and
// Reset in it drop only that. A laze.Builder that was started before the loop can't be used in it: it panics, but
// only once a value breaks a rule. Collect in a slice instead, and build after the loop.
//
// Check panics if v is of any other type. Lists of one structure that no declaration names share a Go type, which
// has the type and the rules of one of them, and so do maps, options and boxes. So declare a list to check it on its
// own. The check of the value that it is in needs no declaration.
func (r *Rules) Check[T laze.Typed](a *laze.Arena, v T) iter.Seq2[Violation, error] {
	return func(yield func(Violation, error) bool) { r.check(a, v.VALUE(), yield) }
}

func (r *Rules) check(a *laze.Arena, v laze.Value, yield func(Violation, error) bool) {
	for g := r.id; ; g = r.b.nodes[g].base {
		if g == noNode {
			panic("lazeprogram: a value of another type than the rules'")
		}
		if t := r.b.typeOf(g); t.Index == v.Type.Index && t.Linked.Hash == v.Type.Linked.Hash {
			break
		}
	}
	err := laze.Validate(a, v)
	if err == nil {
		err = r.run(a, v, yield)
	}
	if err != nil {
		yield(Violation{}, err)
	}
}

// run runs the check of v in a, until it ends or yield returns false.
func (r *Rules) run(a *laze.Arena, v laze.Value, yield func(Violation, error) bool) error {
	in := (*arena.Arena)(a)
	mark := in.Mark()
	defer in.Release(&mark)
	if v.Type.Pass() == laze.PassBits {
		// A scalar is in no arena, and has its place on the stack.
		at, ok := in.Push(8, 8)
		if !ok {
			return laze.ErrTooLarge
		}
		x := laze.View{Arena: a, Offset: at}
		x.PutU64(0, v.Arg.Bits)
		v.Arg = x.Arg()
	}
	m := begin(a)
	defer m.end(a)
	m.r = run{b: r.b}
	if v.Arg.Arena != nil {
		m.setMem(0, v.Arg.Arena)
	}
	if m.ready(a, r.b.sizes, 0) {
		r.exec(m, v, yield)
	}
	switch m.stop {
	case stopArena:
		return laze.ErrTooLarge
	case stopCost:
		return &CheckError{string(r.b.appendPath(nil, m.piece, m.mems[0]))}
	case stopRefused:
		mark.OK = m.err == nil
		return m.err
	}
	mark.OK = true
	return nil
}

// exec runs the check of v in m, until it ends, or m.stop says why it stopped, with the
// frames those of the rule's path. That is stopRefused if yield returned false, or if the loop failed with m.err.
func (r *Rules) exec(m *machine, v laze.Value, yield func(Violation, error) bool) {
	if r.root == nil {
		return
	}
	m.r.p = &r.b.programs[r.root.k]
	c := m.pushCheck(0, 0)
	if c == nil {
		return
	}
	clear(c[:])
	c.put(checkK, r.root.k)
	c.put(checkNode, r.root.node)
	pass := v.Type.Pass()
	switch {
	case pass == laze.PassRange:
		c.put(checkRead, isRead)
	case r.b.nodes[r.root.node].kind == layout.NodeKindBox:
		c.put(checkRead, isTarget)
	}
	c.put(checkOff, v.Arg.View().Offset)
	sp, pc := m.enter(r.root.fn, 0)
	if pass == laze.PassRange && pc >= 0 {
		this, _, _ := m.passed(0, r.root.node, pass, v.Arg)
		m.set(m.locals, this)
	}
	for pc >= 0 && m.exec(sp, pc) == exitRule {
		q := &m.paused
		x := &m.r.p.rules[q.rule]
		more := true
		err := m.a.Run(func() error {
			if more = yield(Violation{x.id, x.message, q.failed, r.b, m.piece, m.mems[0]}, nil); !more {
				m.a.Call().Err = nil // A loop that is over takes no error.
			}
			return nil
		})
		// What the loop added stays.
		if m.base = m.a.Len(); err != nil || !more {
			m.stop, m.err = stopRefused, err
			return
		}
		sp, pc = q.sp, q.pc
	}
}

// checkFrame is a frame of a check in the trail of the machine: where its caller goes on, the bundle whose program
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
	checkNode  = 20
	checkOff   = 24
	checkStep  = 28 // the step to the value, one of the steps below with an index in its low bits
	checkAt    = 32 // the value's offset when the frame was made, where a key step reads its key
	checkNext  = 36 // the next element or entry that each checks, or in a rule's frame the rule
	checkRead  = 40 // the bits below
	checkCount = 44 // how many elements or entries each checks
)

const (
	isRead   = 1 << iota // Local 0 holds the value. One that passes by its handle has no other place.
	isTarget             // checkOff is that of the target of the value, a box, which passes by that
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

// pushCheck pushes a frame that returns to pc and sp in the func running, or returns nil if there is no room. Its
// other fields are the caller's to set. It may move the frames below.
func (m *machine) pushCheck(pc, sp uint32) *checkFrame {
	if len(m.piece) == cap(m.piece) && !m.moreChecks() {
		return nil
	}
	m.piece = m.piece[:len(m.piece)+16*checkCells]
	f := m.topCheck()
	f.put(checkFn, m.fn)
	f.put(checkPc, pc)
	f.put(checkBase, uint32(m.locals))
	f.put(checkSp, sp)
	return f
}

// moreChecks makes room for 4 more frames, or reports false if there is none.
func (m *machine) moreChecks() bool { return m.fail(m.widen(4 * 16 * checkCells)) }

// enterCheck runs check c of the value at off, step from the value being checked, in a new frame that
// returns to sp and pc, as a handler does.
func (m *machine) enterCheck(c *check, off, step uint32, sp, pc int) (int, int) {
	f := m.pushCheck(uint32(pc), uint32(sp))
	if f == nil {
		return sp, exitStop
	}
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
	if read := f.get(checkRead) & isRead; read == 0 {
		f.put(checkRead, 0)
	} else {
		f.put(checkRead, read)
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

// topCheck returns the innermost frame of a check, and checkBelow the one below it.
func (m *machine) topCheck() *checkFrame {
	return (*checkFrame)(m.piece[len(m.piece)-16*checkCells:])
}

func (m *machine) checkBelow() *checkFrame {
	return (*checkFrame)(m.piece[len(m.piece)-2*16*checkCells:])
}

// popCheck drops the innermost frame.
func (m *machine) popCheck() { m.piece = m.piece[:len(m.piece)-16*checkCells] }

// nextElement makes c, the frame of an element or entry of the list or map of f, the frame of the next
// one, whose check is x. It reports false if there is none.
func (m *machine) nextElement(f, c *checkFrame, x *check) bool {
	i := f.get(checkNext)
	if i == f.get(checkCount) {
		return false
	}
	f.put(checkNext, i+1)
	off := c.get(checkAt) + x.size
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

// token returns what the step of f, a frame below above, adds to a path after a /, unescaped, or false if
// it adds nothing. A field of a map's entry adds nothing, as the entry's key did.
func (b *bundles) token(above, f *checkFrame, mem []byte, buf *[21]byte) ([]byte, bool) {
	if above.get(checkStep)&^stepIndexBits == stepKey {
		return nil, false
	}
	step, node := f.get(checkStep), above.get(checkNode)
	i := step & stepIndexBits
	switch step &^ stepIndexBits {
	case stepField, stepCase:
		if b.nodes[node].kind == layout.NodeKindResult {
			return append(buf[:0], [2]string{"ok", "error"}[i]...), true
		}
		box, _ := meta.NodeOf(b.typeOf(node)).Json().Get()
		j := box.Get()
		rest, ok := j.Rest().Get()
		return j.Names().At(i).Bytes(), !ok || rest != i
	case stepIndex:
		return strconv.AppendUint(buf[:0], uint64(i), 10), true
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
	for trail := m.piece; len(trail) > 0; trail = trail[16*checkCells:] {
		f := (*checkFrame)(trail)
		if token, ok := m.r.b.token(above, f, m.mems[0], &buf); ok {
			n += 1 + uint64(len(token))
		}
		above = f
	}
	return n
}
