package lazeprogram

import (
	"bytes"
	"cmp"
	"math"
	"math/bits"
	"strconv"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/program"
)

// maxCompareDepth is the most frames an equality walk or an argument's walk enters: lists, maps, objects
// and optionals nested in each other (spec/program.md Equality).
const maxCompareDepth = 512

// flag is the bit of an instruction's a that marks an optional step, the pair form, a call that writes
// into the output, or a variant whose case adds no step to a path.
const flag = 1 << 23

// callCells is the cells of a record of regCalls, a define call: where its caller goes on, its func, pc,
// base and stack pointer without the args, and in the second cell where the output of the call starts in
// regOut, or streamed.
const callCells = 2

// remove is the mark of a map literal's key whose entry removes it, until the map is sealed.
const remove = 0x40

// run is what one run reads: the bundles loaded, the program running bound to them, and the
// memories of the values it reads, each of which has validated. A validated value's inline part
// and regions end within its arena, which is at most 2^32 - 1 bytes, so the offset of a field,
// payload or element of one needs no check (spec/layout.md Validation).
//
// Memory 0 holds a template instance's values, or the value a check reads. Memories 1 to 9 hold
// the arguments of a render that are in memory, then the values it built, for the results of its calls.
type run struct {
	b      *bundles
	p      *bound
	values []slot // the slots of a template instance's values, in memory 0, which value reads
}

// machine is the state of one run: its memory in the caller's laze.Work, its counters, and the func running.
//
// Memory holds everything a run keeps in proportion to its program and its values: the slot stack,
// the values it builds, the scratch of its operations and validations, a render's output stack and
// define calls, a check's frames, and the frames of the walks of equality, arguments and JSON. A run that needs more than the work has stops with stopArena.
//
// A machine is a local variable of the run. Nothing that the run calls gets its address, so it stays on the
// stack.
type machine struct {
	memory
	r      run
	render render // where a render writes
	limits laze.Limits
	steps  uint64
	bytes  uint64 // the bytes since the machine was last reset
	most   uint64 // the most bytes between two earlier resets
	stop   uint8
	fn     uint32    // the func running
	locals int       // the slot of its first local
	words  []uint32  // its code
	at     [2]uint32 // the func and pc of the instruction where exec returned
	paused paused    // where the run last paused
	// Why a run stopped: the message of a stopRender, stopAt or stopCall, the position of a stopAt
	// or stopCall, the code and member of a stopCall, and the error of the sink of a stopRefused or of
	// the member of a stopCall.
	msg  string
	pos  uint32
	code string
	host uint32
	err  error
}

// paused is where a run paused, for a host call or at a rule a value broke: its stack pointer and pc in
// the func running. For a call, it is the call of host function host from source position offset, whose
// arguments are the args slots from sp, and stream if it writes into the output. For a rule, it is the
// rule of the program running, and whether it failed to evaluate.
type paused struct {
	sp, pc       int
	host, offset uint32
	args         int
	stream       bool
	rule         uint32
	failed       bool
}

// spend adds what the run spent to the work's.
func (m *machine) spend(work *laze.Work) {
	spent := m.spent()
	work.Spent.Steps += spent.Steps
	work.Spent.Bytes += spent.Bytes
}

// lend gives the work to code that the run calls while it waits, with memory and what is left of the limits.
func (m *machine) lend(memory []byte) laze.Loan {
	return m.work.Lend(memory, laze.Limits{Steps: m.limits.Steps - m.steps, Bytes: m.limits.Bytes - m.bytes, Output: math.MaxUint32, Depth: 64})
}

// take ends a loan. What the code spent counts as the run's, also if it failed. It stops a run that is then
// past its limits.
func (m *machine) take(l laze.Loan) bool {
	spent := m.work.Return(l)
	m.work.Spent.Steps -= spent.Steps
	m.work.Spent.Bytes -= spent.Bytes
	m.steps += spent.Steps
	m.bytes += spent.Bytes
	switch {
	case m.steps > m.limits.Steps:
		m.stop = stopCost
		return false
	case m.bytes > m.limits.Bytes:
		m.stop = stopMemory
		return false
	}
	return true
}

// runPlan returns the plan of a run of programs of at most s: room on the stack for args
// arguments and a frame of the largest func, scratch for the largest regex, and room for the bytes
// need gives each other region, and for those want gives if they fit.
func runPlan(s sizes, args int, need, want [regions]int) plan {
	need[regStack] = 16 * (args + int(s.stack+s.locals))
	need[regRegex] = reScratch(s.regex)
	return newPlan(need, want)
}

// ready readies the run in work to run within l, its memory laid out as p gives it,
// with the regex scratch in use. It reports false with stopArena if work can't hold what the
// plan needs.
func (m *machine) ready(work *laze.Work, p *plan, l laze.Limits) bool {
	m.limit(l)
	if !m.fail(m.open(work, p)) {
		return false
	}
	m.setUsed(regRegex, 16*m.regs[regRegex].cap)
	return true
}

// fail returns false with stopArena if ok is false, as an operation that ran out of memory does.
func (m *machine) fail(ok bool) bool {
	if !ok {
		m.stop = stopArena
	}
	return ok
}

// get returns slot i of the stack, which holds at least i + 1 slots.
func (m *machine) get(i int) slot { return ld(m.stack, 16*i) }

// set stores s in slot i of the stack.
func (m *machine) set(i int, s slot) { st(m.stack, 16*i, s) }

// height returns the slots in use on the stack.
func (m *machine) height() int { return m.regs[regStack].used / 16 }

// resize makes the stack n slots, the slots it gains empty.
func (m *machine) resize(n int) bool {
	h := m.height()
	if n > h {
		if !m.fail(m.room(regStack, 16*(n-h), 0)) {
			return false
		}
		at := m.regs[regStack].at
		clear(m.buf[16*(at+h) : 16*(at+n)])
	}
	m.setUsed(regStack, 16*n)
	return true
}

// pushArg pushes s on the stack, as the next argument of a render's func.
func (m *machine) pushArg(s slot) bool {
	h := m.height()
	if !m.fail(m.room(regStack, 16, 0)) {
		return false
	}
	m.setUsed(regStack, 16*(h+1))
	m.set(h, s)
	return true
}

// enter starts func f with its frame from slot locals of the stack: its params, the slots from there,
// then its other locals, and room for its operands. It returns the stack pointer of the frame's
// first operand and the func's first pc, or exitStop as the pc, as a handler does.
func (m *machine) enter(f uint32, locals int) (int, int) {
	fu := &m.r.p.funcs[f]
	m.fn, m.locals, m.words = f, locals, fu.code
	sp := locals + int(fu.locals)
	if end := sp + int(fu.stack); m.height() < end && !m.resize(end) {
		return sp, exitStop
	}
	return sp, 0
}

// resume goes back to func f, whose frame is the slots from locals.
func (m *machine) resume(f, locals uint32) {
	m.fn, m.locals, m.words = f, int(locals), m.r.p.funcs[f].code
}

// word returns the word at pc of the func running, as the int of a pc or an index.
func (m *machine) word(pc int) int { return int(m.words[pc]) }

// These are why exec returns, each less than any pc.
const (
	exitStop = -1 - iota // the run stopped, for the reason m.stop gives
	exitDone             // the func it started at ended
	exitHost             // it paused for a host call, as m.paused gives it
	exitRule             // it paused at a rule a value broke, as m.paused gives it
)

// extraWords returns how many words of code follow the word of an instruction op with a.
func extraWords(op program.Opcode, a uint32) uint32 {
	switch op {
	case program.OpcodeCheckCase:
		return a &^ flag
	case program.OpcodeIterLists:
		return 2
	case program.OpcodeCheck, program.OpcodeEach, program.OpcodeBranch, program.OpcodeSel, program.OpcodeIndex,
		program.OpcodeIterInit, program.OpcodeIterNext, program.OpcodeIterList, program.OpcodeAllJoin,
		program.OpcodeExistsJoin, program.OpcodePushAcc, program.OpcodeExitIfError, program.OpcodeForNext,
		program.OpcodeMapPutAt, program.OpcodeCallHost, program.OpcodeCallDefine:
		return 1
	}
	return 0
}

// exec is the one loop that runs funcs: a check's, which ends at checkEnd, or a render's, which ends at
// its first func's end. It goes on in the func that enter started, from pc with the stack pointer sp: at
// its start, or where the run paused, past the result of a call. A render pauses at a host call,
// which its caller makes, and a check at a rule a value broke. The defines a render calls, and the
// checks and rules a check calls, run in frames of the regions regCalls and regChecks, not on the
// native stack. It returns an exit. On a stop or a host call, m.at holds the func and pc of the
// instruction.
//
// A handler runs one instruction, whose word is w, with the stack pointer sp and pc past the word. It
// returns the stack pointer and the pc of the next instruction, or one of the exits as the pc. The loop
// only pays and calls the handler of each instruction, so that the compiler gives each handler the
// registers for its own values. It calls them by name, as a call through a table of funcs would move the
// machine to the heap.
func (m *machine) exec(sp, pc int) int {
	for {
		w := m.words[pc]
		if program.Opcode(w&0xff) < program.OpcodeRule {
			// This is m.pay(1), whose result compiles to more branches in this loop.
			if m.steps >= m.limits.Steps {
				m.stop = stopCost
				m.at = [2]uint32{m.fn, uint32(pc)}
				return exitStop
			}
			m.steps++
		}
		here := pc
		pc++
		switch program.Opcode(uint8(w)) {
		case program.OpcodeRet:
			sp, pc = opRet(m, w, sp, pc)
		case program.OpcodeJump:
			sp, pc = opJump(m, w, sp, pc)
		case program.OpcodeJumpUnlessTrue:
			sp, pc = opJumpUnlessTrue(m, w, sp, pc)
		case program.OpcodeJumpUnlessFalse:
			sp, pc = opJumpUnlessFalse(m, w, sp, pc)
		case program.OpcodeBranch:
			sp, pc = opBranch(m, w, sp, pc)
		case program.OpcodeAndLeft:
			sp, pc = opAndLeft(m, w, sp, pc)
		case program.OpcodeOrLeft:
			sp, pc = opOrLeft(m, w, sp, pc)
		case program.OpcodeAndJoin:
			sp, pc = opAndJoin(m, w, sp, pc)
		case program.OpcodeOrJoin:
			sp, pc = opOrJoin(m, w, sp, pc)
		case program.OpcodeOptOr, program.OpcodeOptOrValue:
			sp, pc = opOptOr(m, w, sp, pc)
		case program.OpcodeLoad:
			sp, pc = opLoad(m, w, sp, pc)
		case program.OpcodeStore:
			sp, pc = opStore(m, w, sp, pc)
		case program.OpcodeConst:
			sp, pc = opConst(m, w, sp, pc)
		case program.OpcodeNone:
			sp, pc = opNone(m, w, sp, pc)
		case program.OpcodeSel:
			sp, pc = opSel(m, w, sp, pc)
		case program.OpcodeIndex:
			sp, pc = opIndex(m, w, sp, pc)
		case program.OpcodeHasSel:
			sp, pc = opHasSel(m, w, sp, pc)
		case program.OpcodeChainEnd:
			sp, pc = opChainEnd(m, w, sp, pc)
		case program.OpcodeNoneFalse:
			sp, pc = opNoneFalse(m, w, sp, pc)
		case program.OpcodeEq:
			sp, pc = opEq(m, w, sp, pc)
		case program.OpcodeNe:
			sp, pc = opNe(m, w, sp, pc)
		case program.OpcodeLt:
			sp, pc = opLt(m, w, sp, pc)
		case program.OpcodeLe:
			sp, pc = opLe(m, w, sp, pc)
		case program.OpcodeGt:
			sp, pc = opGt(m, w, sp, pc)
		case program.OpcodeGe:
			sp, pc = opGe(m, w, sp, pc)
		case program.OpcodeAdd:
			sp, pc = opAdd(m, w, sp, pc)
		case program.OpcodeSub:
			sp, pc = opSub(m, w, sp, pc)
		case program.OpcodeMul:
			sp, pc = opMul(m, w, sp, pc)
		case program.OpcodeDiv, program.OpcodeMod, program.OpcodeIn:
			sp, pc = opBinary(m, w, sp, pc)
		case program.OpcodeNeg:
			sp, pc = opNeg(m, w, sp, pc)
		case program.OpcodeNot:
			sp, pc = opNot(m, w, sp, pc)
		case program.OpcodeIterInit:
			sp, pc = opIterInit(m, w, sp, pc)
		case program.OpcodeIterNext:
			sp, pc = opIterNext(m, w, sp, pc)
		case program.OpcodeIterList:
			sp, pc = opIterList(m, w, sp, pc)
		case program.OpcodeIterLists:
			sp, pc = opIterLists(m, w, sp, pc)
		case program.OpcodeAllJoin, program.OpcodeExistsJoin:
			sp, pc = opLoopJoin(m, w, sp, pc)
		case program.OpcodePushAcc:
			sp, pc = opPushAcc(m, w, sp, pc)
		case program.OpcodeListNew:
			sp, pc = opListNew(m, w, sp, pc)
		case program.OpcodeListPush, program.OpcodeListPushOpt:
			sp, pc = opListPush(m, w, sp, pc)
		case program.OpcodeMapNew:
			sp, pc = opMapNew(m, w, sp, pc)
		case program.OpcodeMapPut, program.OpcodeMapPutOpt:
			sp, pc = opMapPut(m, w, sp, pc)
		case program.OpcodeMapPutAt:
			sp, pc = opMapPutAt(m, w, sp, pc)
		case program.OpcodeMapSeal:
			sp, pc = opMapSeal(m, w, sp, pc)
		case program.OpcodeCall:
			sp, pc = opCall(m, w, sp, pc)
		case program.OpcodeMatches:
			sp, pc = opMatches(m, w, sp, pc)
		case program.OpcodeCallHost:
			sp, pc = opCallHost(m, w, sp, pc)
		case program.OpcodeCallDefine:
			sp, pc = opCallDefine(m, w, sp, pc)
		case program.OpcodeExitIfError:
			sp, pc = opExitIfError(m, w, sp, pc)
		case program.OpcodeText:
			sp, pc = opText(m, w, sp, pc)
		case program.OpcodeEmit:
			sp, pc = opEmit(m, w, sp, pc)
		case program.OpcodeTest:
			sp, pc = opTest(m, w, sp, pc)
		case program.OpcodeBind:
			sp, pc = opBind(m, w, sp, pc)
		case program.OpcodeValue:
			sp, pc = opValue(m, w, sp, pc)
		case program.OpcodeForInit:
			sp, pc = opForInit(m, w, sp, pc)
		case program.OpcodeForNext:
			sp, pc = opForNext(m, w, sp, pc)
		case program.OpcodeEnd:
			sp, pc = opEnd(m, w, sp, pc)
		case program.OpcodeRule:
			sp, pc = opRule(m, w, sp, pc)
		case program.OpcodeCheck:
			sp, pc = opCheck(m, w, sp, pc)
		case program.OpcodeCheckCase:
			sp, pc = opCheckCase(m, w, sp, pc)
		case program.OpcodeEach:
			sp, pc = opEach(m, w, sp, pc)
		case program.OpcodeCheckEnd:
			sp, pc = opCheckEnd(m, w, sp, pc)
		}
		if pc < 0 {
			m.at = [2]uint32{m.fn, uint32(here)}
			return pc
		}
	}
}

// startLoop starts a loop over the list or map v whose locals are the slots from r: its items at
// r, and at r + 1 its position, whose a is the length.
func (m *machine) startLoop(r int, v slot) {
	m.set(r, m.items(v))
	m.set(r+1, intSlot(0).withA(v.a()))
}

// setNext stores item i of the items in slot from of the stack in slot at.
func (m *machine) setNext(at, from int, i uint32) bool {
	v, ok := m.next(m.get(from), i)
	if ok {
		m.set(at, v)
	}
	return ok
}

// firstError returns the index of the first error of args, or -1.
func firstError(args []slot) int {
	for i, s := range args {
		if s.isError() {
			return i
		}
	}
	return -1
}

// firstErrorAt returns the first of the n slots of the stack from from that is an error, or -1.
func (m *machine) firstErrorAt(from, n int) int {
	for i := from; i < from+n; i++ {
		if m.get(i).isError() {
			return i
		}
	}
	return -1
}

// These are the ways a select or index step ends.
const (
	found uint8 = iota
	absent
	fail
)

// open returns the operand v of a chain step as the step reads it. An optional that no earlier step
// opened loses one somes and is marked. has is false for a none, which is absent.
func open(v slot) (_ slot, has bool) {
	switch {
	case v.mark()&1 != 0 || v.isError():
		return v, true
	case v.isNone():
		return v, false
	case v.somes() > 0:
		return v.withSomes(v.somes() - 1).withMark(v.mark() | 1), true
	}
	return v, true
}

// settle returns the value a chain step leaves, the found value with the chain's mark, and false
// if it exits the chain.
func settle(r slot, how, mark uint8) (slot, bool) {
	switch how {
	case found:
		return r.withMark(r.mark()&(0x1e|header) | mark), true
	case absent:
		return noneSlot, false
	}
	return r, false
}

// join returns x && y, or with or x || y, of two evaluated terms: the deciding bool, and otherwise the
// first error, or the other bool.
func join(x, y slot, or bool) slot {
	switch {
	case x.is(or) || y.is(or):
		return boolSlot(or)
	case x.isError():
		return x
	case y.isError():
		return y
	}
	return boolSlot(!or)
}

func isList(s slot) bool { t := s.tag(); return t == kindListMem || t == kindListBuilt }

// arity is the number of arguments of each builtin.
var arity = [...]uint32{
	program.BuiltinSize: 1, program.BuiltinContains: 2, program.BuiltinStartsWith: 2, program.BuiltinEndsWith: 2,
	program.BuiltinToInt: 1, program.BuiltinToUint: 1, program.BuiltinToDouble: 1, program.BuiltinToBool: 1, program.BuiltinToString: 1,
	program.BuiltinOptOf: 1, program.BuiltinOptOfNonZero: 1, program.BuiltinHasValue: 1, program.BuiltinValue: 1,
	program.BuiltinCharAt: 2, program.BuiltinIndexOf: 2, program.BuiltinIndexOfFrom: 3, program.BuiltinLastIndexOf: 2,
	program.BuiltinLastIndexOfFrom: 3, program.BuiltinLowerAscii: 1, program.BuiltinUpperAscii: 1, program.BuiltinReplace: 3,
	program.BuiltinReplaceN: 4, program.BuiltinSplit: 2, program.BuiltinSplitN: 3, program.BuiltinSubstring: 2,
	program.BuiltinSubstringRange: 3, program.BuiltinTrim: 1, program.BuiltinJoin: 1, program.BuiltinJoinSep: 2, program.BuiltinQuote: 1,
}

// sel looks up the select s in v, an object or a map, in IfPresent mode when opt. The field of a record
// is read by its load, with no lookup of its node.
func (m *machine) sel(v slot, s *site, opt bool) (slot, uint8, bool) {
	switch {
	case v.isError():
		return v, fail, true
	case v.kind() != kindObject:
		return m.index(v, m.r.p.consts[s.name], opt)
	case s.load == program.LoadNone:
		return m.field(v, s.field, opt)
	}
	f, ok := m.load(v.mem(), s.load, s.loadTy, uint32(v.b)+s.offset)
	return f, found, ok
}

// index looks up v[k], neither an error: an item of a list by an int, or the value of a key of a map.
func (m *machine) index(v, k slot, opt bool) (slot, uint8, bool) {
	if isList(v) {
		i := int64(k.b)
		switch {
		case i >= 0 && uint64(i) < uint64(v.a()):
			e, ok := m.item(v, uint32(i))
			return e, found, ok
		case !opt:
			return errAt(program.ErrorIndexOutOfBounds, 0, 0, uint64(i)), fail, true
		}
		return slot{}, absent, true
	}
	if k.kind() == kindStr && !m.payBytes(uint64(k.a())) {
		return slot{}, 0, false
	}
	i, has := m.find(v, k)
	switch {
	case has:
		f, ok := m.value(v, i)
		return f, found, ok
	case !opt:
		return errAt(program.ErrorNoSuchKey, uint16(k.kind()), k.a(), k.b), fail, true
	}
	return slot{}, absent, true
}

// hasSel returns has(v.f), a bool or an error, for the select s of v, an object or a map.
func (m *machine) hasSel(v slot, s *site) (slot, bool) {
	switch v.kind() {
	case kindError:
		return v, true
	case kindObject:
		// A field or flag is always there, and a case only if it is the one set.
		n := &m.r.b.nodes[v.a()]
		cases := n.kind == layout.NodeKindVariant || n.kind == layout.NodeKindResult
		return boolSlot(!cases || disc(n, m.mems[v.mem()], uint32(v.b)) == s.field), true
	}
	name := m.r.p.consts[s.name]
	if !m.payBytes(uint64(name.a())) {
		return slot{}, false
	}
	_, has := m.find(v, name)
	return boolSlot(has), true
}

// field returns field, case or flag i of the object v, in IfPresent mode when opt.
func (m *machine) field(v slot, i uint32, opt bool) (slot, uint8, bool) {
	t, off, k, b := v.a(), uint32(v.b), v.mem(), m.r.b
	n := &b.nodes[t]
	switch n.kind {
	case layout.NodeKindRecord:
		ft, fo := b.field(t, i)
		f, ok := m.read(k, ft, off+fo, false)
		return f, found, ok
	case layout.NodeKindVariant, layout.NodeKindResult:
		d := disc(n, m.mems[k], off)
		switch {
		case d != i && !opt:
			return errAt(program.ErrorCaseUnset, 0, i, uint64(t)<<32|uint64(d)), fail, true
		case d != i:
			return slot{}, absent, true
		}
		f, ok := m.read(k, b.caseOf(t, i), off+n.align, false)
		return f, found, ok
	}
	flags := le(m.mems[k], off, n.size)
	return boolSlot(flags&(1<<i) != 0), found, true
}

// typedOp runs a binary operator on two operands of kind k, neither of them optional, as its hint
// names them: the compares, and +, - and *, of bools and numbers, with binary's result and cost.
// typed is false for the rest, which binary takes.
func typedOp(op program.Opcode, k uint8, x, y slot) (_ slot, typed bool) {
	a, b := x.b, y.b
	switch op {
	case program.OpcodeAdd, program.OpcodeSub, program.OpcodeMul:
		switch k {
		case kindInt:
			return intOp(op, int64(a), int64(b)), true
		case kindUint:
			return uintOp(op, a, b), true
		case kindDouble:
			return arith(op, k, x, y), true
		}
		return slot{}, false
	case program.OpcodeDiv, program.OpcodeMod, program.OpcodeIn:
		return slot{}, false
	}
	switch k {
	case kindBool, kindUint:
		return boolSlot(compare(op, a, b)), true
	case kindInt:
		return boolSlot(compare(op, int64(a), int64(b))), true
	case kindDouble:
		return boolSlot(compare(op, x.double(), y.double())), true
	}
	return slot{}, false
}

// compare runs a compare op on a and b. A NaN is only != to anything.
func compare[T cmp.Ordered](op program.Opcode, a, b T) bool {
	switch op {
	case program.OpcodeEq:
		return a == b
	case program.OpcodeNe:
		return a != b
	case program.OpcodeLt:
		return a < b
	case program.OpcodeLe:
		return a <= b
	case program.OpcodeGt:
		return a > b
	}
	return a >= b
}

// fits reports whether s is of the kind code names (spec/program.md Instructions), or is an error,
// or the code is 0.
func fits(code uint32, s slot) bool {
	return code < uint32(len(hints)) && hints[code]>>s.tag()&1 != 0
}

// hints holds, for each kind a code names, the tags an operand may have: the kind's and an
// error's, or any for 0.
var hints = [8]uint16{
	0: math.MaxUint16,
	1: 1<<kindError | 1<<kindBool,
	2: 1<<kindError | 1<<kindInt,
	3: 1<<kindError | 1<<kindUint,
	4: 1<<kindError | 1<<kindDouble,
	5: 1<<kindError | 1<<kindStr,
	6: 1<<kindError | 1<<kindListMem | 1<<kindListBuilt,
	7: 1<<kindError | 1<<kindMapMem | 1<<kindMapBuilt,
}

// hinted panics unless operand s of op is an error or of the kind that bits 0 to 3 of hint name.
// An operand of another kind is a compiler bug.
func hinted(op program.Opcode, hint uint32, s slot) {
	if !fits(hint&15, s) {
		unhinted(op, hint&15, s)
	}
}

// unhinted is apart from hinted, so that the machine's loop holds no formatting.
//
//go:noinline
func unhinted(op program.Opcode, hint uint32, s slot) {
	panic("lazeprogram: an operand of " + op.String() + " of kind " + strconv.Itoa(int(s.tag())) + ", not of its hinted kind " + strconv.Itoa(int(hint)))
}

// binary runs a binary operator on operands that are not errors, of types it takes.
func (m *machine) binary(op program.Opcode, x, y slot) (slot, bool) {
	tx, ty := x.tag(), y.tag()
	if tx == kindStr && ty == kindStr && op >= program.OpcodeEq && op <= program.OpcodeGe {
		if !m.payBytes(uint64(x.a()) + uint64(y.a())) {
			return slot{}, false
		}
		var bx, by [4]byte
		return boolSlot(compare(op, bytes.Compare(m.text(x, &bx), m.text(y, &by)), 0)), true
	}
	switch op {
	case program.OpcodeEq:
		return m.eq(x, y)
	case program.OpcodeNe:
		r, ok := m.eq(x, y)
		return boolSlot(!r.is(true)), ok
	case program.OpcodeLt, program.OpcodeLe, program.OpcodeGt, program.OpcodeGe:
		if tx == kindBool {
			return boolSlot(compare(op, x.b, y.b)), true
		}
		c, ok := numCmp(x, y)
		if !ok {
			// A NaN is in no order.
			return boolSlot(false), true
		}
		return boolSlot(compare(op, c, 0)), true
	case program.OpcodeAdd:
		switch {
		case tx == kindStr && ty == kindStr:
			n := uint64(x.a()) + uint64(y.a())
			if !m.payBytes(n) || !m.payBytes(n) || !m.alloc(8+n) || !m.fail(m.free(int(n))) {
				return slot{}, false
			}
			var bx, by [4]byte
			to := append(m.buf[m.top:m.top], m.text(x, &bx)...)
			to = append(to, m.text(y, &by)...)
			return m.commitString(int(n)), true
		case isList(x) && isList(y):
			if x.a() == 0 {
				return y, true
			}
			if y.a() == 0 {
				return x, true
			}
			n := uint64(x.a()) + uint64(y.a())
			if !m.pay(n) || !m.alloc(8+8*n) {
				return slot{}, false
			}
			l, ok := m.block(kindListBuilt, uint32(n), uint32(n), 1)
			if !ok {
				return slot{}, false
			}
			at := int(l.b) + 1
			for _, list := range [2]slot{x, y} {
				for i := range list.a() {
					e, ok := m.item(list, i)
					if !ok {
						return slot{}, false
					}
					m.setSlot(at, e)
					at++
				}
			}
			return l, true
		}
	case program.OpcodeIn:
		switch ty {
		case kindListMem, kindListBuilt:
			for i := range y.a() {
				if !m.pay(1) {
					return slot{}, false
				}
				e, ok := m.item(y, i)
				if !ok {
					return slot{}, false
				}
				r, ok := m.eq(x, e)
				if !ok {
					return slot{}, false
				}
				if r.is(true) {
					return boolSlot(true), true
				}
			}
			return boolSlot(false), true
		case kindMapMem, kindMapBuilt:
			if tx == kindStr && !m.payBytes(uint64(x.a())) {
				return slot{}, false
			}
			_, has := m.find(y, x)
			return boolSlot(has), true
		}
	}
	return arith(op, tx, x, y), true
}

// arith runs an arithmetic op on two numbers of kind k.
func arith(op program.Opcode, k uint8, x, y slot) slot {
	switch k {
	case kindInt:
		return intOp(op, int64(x.b), int64(y.b))
	case kindUint:
		return uintOp(op, x.b, y.b)
	case kindDouble:
		a, b := x.double(), y.double()
		switch op {
		case program.OpcodeAdd:
			return doubleSlot(a + b)
		case program.OpcodeSub:
			return doubleSlot(a - b)
		case program.OpcodeMul:
			return doubleSlot(a * b)
		case program.OpcodeDiv:
			return doubleSlot(a / b)
		}
	}
	panic("lazeprogram: " + op.String() + " of values it does not take")
}

// intOp is a checked arithmetic operator on ints.
func intOp(op program.Opcode, a, b int64) slot {
	var r int64
	switch op {
	case program.OpcodeAdd:
		r = a + b
		if (r^a)&(r^b) < 0 {
			return errSlot(program.ErrorIntOverflow)
		}
	case program.OpcodeSub:
		r = a - b
		if (a^b)&(a^r) < 0 {
			return errSlot(program.ErrorIntOverflow)
		}
	case program.OpcodeMul:
		r = a * b
		if a != 0 && (r/a != b || a == -1 && b == math.MinInt64) {
			return errSlot(program.ErrorIntOverflow)
		}
	case program.OpcodeDiv, program.OpcodeMod:
		switch {
		case b == 0 && op == program.OpcodeDiv:
			return errSlot(program.ErrorDivisionByZero)
		case b == 0:
			return errSlot(program.ErrorModulusByZero)
		case a == math.MinInt64 && b == -1:
			return errSlot(program.ErrorIntOverflow)
		case op == program.OpcodeDiv:
			r = a / b
		default:
			r = a % b
		}
	}
	return intSlot(r)
}

// uintOp is a checked arithmetic operator on uints.
func uintOp(op program.Opcode, a, b uint64) slot {
	var r uint64
	switch op {
	case program.OpcodeAdd:
		var c uint64
		if r, c = bits.Add64(a, b, 0); c != 0 {
			return errSlot(program.ErrorUintOverflow)
		}
	case program.OpcodeSub:
		var c uint64
		if r, c = bits.Sub64(a, b, 0); c != 0 {
			return errSlot(program.ErrorUintOverflow)
		}
	case program.OpcodeMul:
		var hi uint64
		if hi, r = bits.Mul64(a, b); hi != 0 {
			return errSlot(program.ErrorUintOverflow)
		}
	case program.OpcodeDiv, program.OpcodeMod:
		switch {
		case b == 0 && op == program.OpcodeDiv:
			return errSlot(program.ErrorDivisionByZero)
		case b == 0:
			return errSlot(program.ErrorModulusByZero)
		case op == program.OpcodeDiv:
			r = a / b
		default:
			r = a % b
		}
	}
	return uintSlot(r)
}

// block returns a new block of capacity items of width slots, used of them in use, as a slot of
// kind.
func (m *machine) block(kind uint8, used, capacity uint32, width int) (slot, bool) {
	h, ok := m.memory.block(1 + width*int(capacity))
	if !m.fail(ok) {
		return slot{}, false
	}
	m.setSlot(h, mk(kindEmpty, 0, 0, used, uint64(capacity)))
	return mk(kind, 0, 0, used, uint64(h)), true
}

// push returns the built list or map l with the item e appended, or with width 2 the entry of key e
// and value v, in place when nothing shares the block past l's end, else in a copy with room to
// grow.
func (m *machine) push(l, e, v slot, width int) (slot, bool) {
	if !m.alloc(8 * uint64(width)) {
		return slot{}, false
	}
	h := int(l.b)
	head := m.slot(h)
	used, capacity := head.a(), uint32(head.b)
	end := h + 1 + width*int(capacity)
	if l.a() == used && (used < capacity || 16*end == m.top) {
		if used == capacity {
			// The block is the last built value, so it grows in place.
			grown := max(2*capacity, 4)
			if _, ok := m.memory.block(width * int(grown-capacity)); !m.fail(ok) {
				return slot{}, false
			}
			capacity = grown
		}
		at := h + 1 + width*int(used)
		m.setSlot(at, e)
		if width == 2 {
			m.setSlot(at+1, v)
		}
		m.setSlot(h, mk(kindEmpty, 0, 0, used+1, uint64(capacity)))
		return l.withA(l.a() + 1), true
	}
	n := int(l.a())
	c, ok := m.block(l.kind(), l.a()+1, max(2*(l.a()+1), 4), width)
	if !ok {
		return slot{}, false
	}
	at := int(c.b) + 1
	copy(m.buf[16*at:], m.buf[16*(h+1):16*(h+1+width*n)])
	m.setSlot(at+width*n, e)
	if width == 2 {
		m.setSlot(at+width*n+1, v)
	}
	return c, true
}

// seal returns the map literal mp with its entries in key order, the last of each identical key
// kept and removals dropped.
func (m *machine) seal(mp slot) (slot, bool) {
	n := int(mp.a())
	if !m.pay(uint64(n)) {
		return slot{}, false
	}
	at := int(mp.b) + 1
	var keys uint64
	for i := range n {
		if k := m.slot(at + 2*i); k.tag() == kindStr {
			keys += uint64(k.a())
		}
	}
	if !m.payBytes(keys) || !m.sortEntries(at, n) {
		return slot{}, false
	}
	kept := 0
	for i := range n {
		k := m.slot(at + 2*i)
		if i+1 < n && m.keyOrder(k, m.slot(at+2*i+2)) == 0 {
			continue
		}
		if k.mark() != remove {
			copy(m.buf[16*(at+2*kept):], m.buf[16*(at+2*i):16*(at+2*i+2)])
			kept++
		}
	}
	m.setSlot(at-1, m.slot(at-1).withA(uint32(kept)))
	return mp.withA(uint32(kept)), true
}

// sortEntries sorts the n entries of a map at cell at by key order, keeping the order of equal
// keys. It is a merge sort, bottom up, through scratch in the free space.
func (m *machine) sortEntries(at, n int) bool {
	buf := cells(m.top)
	if !m.fail(m.free(16*(buf+2*n) - m.top)) {
		return false
	}
	src, dst := at, buf
	for width := 1; width < n; width *= 2 {
		for lo := 0; lo < n; lo += 2 * width {
			mid, hi := min(lo+width, n), min(lo+2*width, n)
			i, j := lo, mid
			for k := lo; k < hi; k++ {
				right := j < hi && (i >= mid || m.keyOrder(m.slot(src+2*j), m.slot(src+2*i)) < 0)
				from := i
				if right {
					from = j
					j++
				} else {
					i++
				}
				copy(m.buf[16*(dst+2*k):16*(dst+2*k+2)], m.buf[16*(src+2*from):16*(src+2*from+2)])
			}
		}
		src, dst = dst, src
	}
	if src != at {
		copy(m.buf[16*at:16*(at+2*n)], m.buf[16*src:16*(src+2*n)])
	}
	return true
}
