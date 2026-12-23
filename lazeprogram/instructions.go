package lazeprogram

import (
	"encoding/binary"
	"math"
	"strconv"

	"laze.build/laze/internal/program"
)

// handler runs one instruction, whose word is w, with the stack pointer sp and pc past the word. It
// returns the stack pointer and the pc of the next instruction, or one of the exits as the pc.
//
// A handler is a func of the package and not a closure, and reads its operands from the code. So a load
// makes nothing for an instruction, and a run allocates nothing.
type handler func(m *machine, w uint32, sp, pc int) (int, int)

// handlers holds the handler of each opcode. An index of one byte needs no bounds check.
var handlers = [256]handler{
	program.OpcodeRet:             opRet,
	program.OpcodeJump:            opJump,
	program.OpcodeJumpUnlessTrue:  opJumpUnlessTrue,
	program.OpcodeJumpUnlessFalse: opJumpUnlessFalse,
	program.OpcodeBranch:          opBranch,
	program.OpcodeAndLeft:         opAndLeft,
	program.OpcodeOrLeft:          opOrLeft,
	program.OpcodeAndJoin:         opAndJoin,
	program.OpcodeOrJoin:          opOrJoin,
	program.OpcodeOptOr:           opOptOr,
	program.OpcodeOptOrValue:      opOptOr,
	program.OpcodeLoad:            opLoad,
	program.OpcodeStore:           opStore,
	program.OpcodeConst:           opConst,
	program.OpcodeNone:            opNone,
	program.OpcodeSel:             opSel,
	program.OpcodeIndex:           opIndex,
	program.OpcodeHasSel:          opHasSel,
	program.OpcodeChainEnd:        opChainEnd,
	program.OpcodeNoneFalse:       opNoneFalse,
	program.OpcodeEq:              opEq,
	program.OpcodeNe:              opNe,
	program.OpcodeLt:              opLt,
	program.OpcodeLe:              opLe,
	program.OpcodeGt:              opGt,
	program.OpcodeGe:              opGe,
	program.OpcodeAdd:             opAdd,
	program.OpcodeSub:             opSub,
	program.OpcodeMul:             opMul,
	program.OpcodeDiv:             opBinary,
	program.OpcodeMod:             opBinary,
	program.OpcodeNeg:             opNeg,
	program.OpcodeNot:             opNot,
	program.OpcodeIn:              opBinary,
	program.OpcodeIterInit:        opIterInit,
	program.OpcodeIterNext:        opIterNext,
	program.OpcodeIterList:        opIterList,
	program.OpcodeIterLists:       opIterLists,
	program.OpcodeAllJoin:         opLoopJoin,
	program.OpcodeExistsJoin:      opLoopJoin,
	program.OpcodePushAcc:         opPushAcc,
	program.OpcodeListNew:         opListNew,
	program.OpcodeListPush:        opListPush,
	program.OpcodeListPushOpt:     opListPush,
	program.OpcodeMapNew:          opMapNew,
	program.OpcodeMapPut:          opMapPut,
	program.OpcodeMapPutOpt:       opMapPut,
	program.OpcodeMapPutAt:        opMapPutAt,
	program.OpcodeMapSeal:         opMapSeal,
	program.OpcodeCall:            opCall,
	program.OpcodeMatches:         opMatches,
	program.OpcodeCallHost:        opCallHost,
	program.OpcodeCallDefine:      opCallDefine,
	program.OpcodeExitIfError:     opExitIfError,
	program.OpcodeText:            opText,
	program.OpcodeEmit:            opEmit,
	program.OpcodeTest:            opTest,
	program.OpcodeBind:            opBind,
	program.OpcodeValue:           opValue,
	program.OpcodeForInit:         opForInit,
	program.OpcodeForNext:         opForNext,
	program.OpcodeEnd:             opEnd,
	program.OpcodeRule:            opRule,
	program.OpcodeCheck:           opCheck,
	program.OpcodeCheckCase:       opCheckCase,
	program.OpcodeEach:            opEach,
	program.OpcodeCheckEnd:        opCheckEnd,
}

// opRet returns from a rule's func, the only one that returns. What it built goes with it.
func opRet(m *machine, _ uint32, sp, _ int) (int, int) {
	c := m.topCheck()
	m.regs[regChecks].used -= len(c)
	r := m.get(sp - 1)
	sp, pc := m.leave(c)
	m.reset()
	if !r.is(true) {
		if !m.pay(m.pathBytes()) {
			return sp, exitStop
		}
		m.paused = paused{pc: pc, sp: sp, rule: c.get(checkNext), failed: r.isError()}
		return sp, exitRule
	}
	return sp, pc
}

func opJump(_ *machine, w uint32, sp, _ int) (int, int) { return sp, int(w >> 8) }

func opJumpUnlessTrue(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	if !m.get(sp).is(true) {
		pc = int(w >> 8)
	}
	return sp, pc
}

func opJumpUnlessFalse(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	if !m.get(sp).is(false) {
		pc = int(w >> 8)
	}
	return sp, pc
}

func opBranch(m *machine, w uint32, sp, pc int) (int, int) {
	switch c := m.get(sp - 1); {
	case c.is(true):
		return sp - 1, pc + 1
	case c.is(false):
		return sp - 1, int(w >> 8)
	}
	return sp, m.word(pc)
}

func opAndLeft(m *machine, w uint32, sp, pc int) (int, int) {
	if m.get(sp - 1).is(false) {
		pc = int(w >> 8)
	}
	return sp, pc
}

func opOrLeft(m *machine, w uint32, sp, pc int) (int, int) {
	if m.get(sp - 1).is(true) {
		pc = int(w >> 8)
	}
	return sp, pc
}

func opAndJoin(m *machine, _ uint32, sp, pc int) (int, int) {
	sp--
	m.set(sp-1, join(m.get(sp-1), m.get(sp), false))
	return sp, pc
}

func opOrJoin(m *machine, _ uint32, sp, pc int) (int, int) {
	sp--
	m.set(sp-1, join(m.get(sp-1), m.get(sp), true))
	return sp, pc
}

// opOptOr runs optOr and optOrValue.
func opOptOr(m *machine, w uint32, sp, pc int) (int, int) {
	t := m.get(sp - 1)
	if t.isNone() {
		return sp - 1, pc
	}
	if !t.isError() && program.Opcode(w&0xff) == program.OpcodeOptOrValue {
		m.set(sp-1, t.withSomes(t.somes()-1))
	}
	return sp, int(w >> 8)
}

func opLoad(m *machine, w uint32, sp, pc int) (int, int) {
	m.set(sp, m.get(m.locals+int(w>>8)))
	return sp + 1, pc
}

func opStore(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	m.set(m.locals+int(w>>8), m.get(sp))
	return sp, pc
}

func opConst(m *machine, w uint32, sp, pc int) (int, int) {
	m.set(sp, m.r.p.consts[w>>8])
	return sp + 1, pc
}

func opNone(m *machine, _ uint32, sp, pc int) (int, int) {
	m.set(sp, noneSlot)
	return sp + 1, pc
}

func opSel(m *machine, w uint32, sp, pc int) (int, int) {
	a := w >> 8
	s := &m.r.p.sites[a&^flag]
	opt := a&flag != 0
	r, how := noneSlot, absent
	v, has := open(m.get(sp - 1))
	if has {
		var ok bool
		if r, how, ok = m.sel(v, s, opt || v.mark()&1 != 0); !ok {
			return sp, exitStop
		}
	}
	r, stays := settle(r, how, v.mark()&1|uint8(b2u(opt)))
	m.set(sp-1, r)
	if !stays {
		return sp, m.word(pc)
	}
	return sp, pc + 1
}

func opIndex(m *machine, w uint32, sp, pc int) (int, int) {
	opt := w>>8&flag != 0
	sp--
	k := m.get(sp)
	v, has := open(m.get(sp - 1))
	r, how := noneSlot, absent
	switch {
	case k.isError():
		r, how = k, fail
	case has && v.isError():
		r, how = v, fail
	case has:
		var ok bool
		if r, how, ok = m.index(v, k, opt || v.mark()&1 != 0); !ok {
			return sp, exitStop
		}
	}
	r, stays := settle(r, how, v.mark()&1|uint8(b2u(opt)))
	m.set(sp-1, r)
	if !stays {
		return sp, m.word(pc)
	}
	return sp, pc + 1
}

func opHasSel(m *machine, w uint32, sp, pc int) (int, int) {
	r := boolSlot(false)
	if v, has := open(m.get(sp - 1)); has {
		var ok bool
		if r, ok = m.hasSel(v, &m.r.p.sites[w>>8]); !ok {
			return sp, exitStop
		}
	}
	m.set(sp-1, r)
	return sp, pc
}

func opChainEnd(m *machine, _ uint32, sp, pc int) (int, int) {
	if v := m.get(sp - 1); v.mark()&1 != 0 {
		v, ok := m.some(v.withMark(v.mark() &^ 1))
		if !ok {
			return sp, exitStop
		}
		m.set(sp-1, v)
	}
	return sp, pc
}

func opNoneFalse(m *machine, _ uint32, sp, pc int) (int, int) {
	if m.get(sp - 1).isNone() {
		m.set(sp-1, boolSlot(false))
	}
	return sp, pc
}

// The compares, and +, - and *, of two ints that are not optional take none of binary's cases.

func opEq(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, boolSlot(x.b == y.b))
	return sp - 1, pc
}

func opNe(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, boolSlot(x.b != y.b))
	return sp - 1, pc
}

func opLt(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, boolSlot(int64(x.b) < int64(y.b)))
	return sp - 1, pc
}

func opLe(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, boolSlot(int64(x.b) <= int64(y.b)))
	return sp - 1, pc
}

func opGt(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, boolSlot(int64(x.b) > int64(y.b)))
	return sp - 1, pc
}

func opGe(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, boolSlot(int64(x.b) >= int64(y.b)))
	return sp - 1, pc
}

func opAdd(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, intOp(program.OpcodeAdd, int64(x.b), int64(y.b)))
	return sp - 1, pc
}

func opSub(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, intOp(program.OpcodeSub, int64(x.b), int64(y.b)))
	return sp - 1, pc
}

func opMul(m *machine, w uint32, sp, pc int) (int, int) {
	x, y := m.get(sp-2), m.get(sp-1)
	if !ints(x, y) {
		return m.operate(w, x, y, sp, pc)
	}
	m.set(sp-2, intOp(program.OpcodeMul, int64(x.b), int64(y.b)))
	return sp - 1, pc
}

// opBinary runs div, mod and in.
func opBinary(m *machine, w uint32, sp, pc int) (int, int) {
	return m.operate(w, m.get(sp-2), m.get(sp-1), sp, pc)
}

// ints reports whether x and y are ints, neither optional.
func ints(x, y slot) bool {
	return uint32(x.lo) == uint32(kindInt) && uint32(y.lo) == uint32(kindInt)
}

// operate runs the binary operator of w on its operands x and y, of any kinds it takes, as its handler.
func (m *machine) operate(w uint32, x, y slot, sp, pc int) (int, int) {
	op, a := program.Opcode(w&0xff), w>>8
	sp--
	// The hint a names the kinds of x and y. Two operands of one kind it names, neither optional, need
	// none of binary's cases for a compare or +, - and *.
	k := uint8(a & 0xf)
	if a&0xff == uint32(k)*0x11 && uint32(x.lo) == uint32(k) && uint32(y.lo) == uint32(k) {
		if r, typed := typedOp(op, k, x, y); typed {
			m.set(sp-1, r)
			return sp, pc
		}
	}
	hinted(op, a, x)
	hinted(op, a>>4, y)
	r := x
	switch {
	case x.isError():
	case y.isError():
		r = y
	default:
		var ok bool
		if r, ok = m.binary(op, x, y); !ok {
			return sp, exitStop
		}
	}
	m.set(sp-1, r)
	return sp, pc
}

func opNeg(m *machine, w uint32, sp, pc int) (int, int) {
	x := m.get(sp - 1)
	hinted(program.OpcodeNeg, w>>8, x)
	switch t := x.tag(); {
	case t == kindError:
	case t == kindInt && int64(x.b) == math.MinInt64:
		m.set(sp-1, errSlot(program.ErrorIntOverflow))
	case t == kindInt:
		m.set(sp-1, intSlot(-int64(x.b)))
	default:
		m.set(sp-1, doubleSlot(-x.double()))
	}
	return sp, pc
}

func opNot(m *machine, w uint32, sp, pc int) (int, int) {
	x := m.get(sp - 1)
	hinted(program.OpcodeNot, w>>8, x)
	if x.tag() != kindError {
		m.set(sp-1, boolSlot(x.b == 0))
	}
	return sp, pc
}

func opIterInit(m *machine, w uint32, sp, pc int) (int, int) {
	v := m.get(sp - 1)
	if v.isError() {
		return sp, m.word(pc)
	}
	m.startLoop(m.locals+int(w>>8), v)
	return sp - 1, pc + 1
}

func opIterNext(m *machine, w uint32, sp, pc int) (int, int) {
	a := w >> 8
	r := m.locals + int(a&^flag)
	at := m.get(r + 1)
	if at.b == uint64(at.a()) {
		return sp, m.word(pc)
	}
	v, ok := m.next(m.get(r), uint32(at.b))
	if !ok {
		return sp, exitStop
	}
	m.set(r+2, v)
	if a&flag != 0 && !m.setNext(r+4, r+3, uint32(at.b)) {
		return sp, exitStop
	}
	m.set(r+1, slot{at.lo, at.b + 1})
	return sp, pc + 1
}

func opIterList(m *machine, w uint32, sp, pc int) (int, int) {
	x, list := m.get(sp-2), m.get(sp-1)
	if !isList(list) || x.isError() {
		return sp, m.word(pc)
	}
	m.startLoop(m.locals+int(w>>8), list)
	return sp - 1, pc + 1
}

func opIterLists(m *machine, w uint32, sp, pc int) (int, int) {
	a := w >> 8
	x, y := m.get(sp-2), m.get(sp-1)
	switch {
	case !isList(x) || !isList(y):
		return sp, m.word(pc)
	case x.a() != y.a():
		m.set(sp-2, boolSlot(a&flag != 0))
		return sp - 1, m.word(pc + 1)
	}
	r := m.locals + int(a&^flag)
	m.startLoop(r, x)
	m.set(r+3, m.items(y))
	return sp - 2, pc + 2
}

// opLoopJoin runs allJoin and existsJoin.
func opLoopJoin(m *machine, w uint32, sp, pc int) (int, int) {
	or := program.Opcode(w&0xff) == program.OpcodeExistsJoin
	acc := m.locals + int(w>>8) + 3
	sp--
	v := join(m.get(acc), m.get(sp), or)
	m.set(acc, v)
	if !v.is(or) {
		return sp, m.word(pc)
	}
	return sp, pc + 1
}

func opPushAcc(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	r := m.locals + int(w>>8)
	acc, e := m.get(r+3), m.get(sp)
	if !acc.isError() {
		v := e
		if !e.isError() {
			var ok bool
			if v, ok = m.push(acc, e, slot{}, 1); !ok {
				return sp, exitStop
			}
		}
		m.set(r+3, v)
	}
	return sp, m.word(pc)
}

// opListNew does not reserve its capacity hint. A literal that ends early would otherwise leave
// scratch that the bytes counter never paid for (spec/program.md Built values).
func opListNew(m *machine, _ uint32, sp, pc int) (int, int) {
	if !m.alloc(8) {
		return sp, exitStop
	}
	l, ok := m.block(kindListBuilt, 0, 0, 1)
	if !ok {
		return sp, exitStop
	}
	m.set(sp, l)
	return sp + 1, pc
}

// opListPush runs listPush and listPushOpt.
func opListPush(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	list, e := m.get(sp-1), m.get(sp)
	r, ok := list, true
	switch {
	case list.isError():
	case e.isError():
		r = e
	case program.Opcode(w&0xff) == program.OpcodeListPush:
		r, ok = m.push(list, e, slot{}, 1)
	case !e.isNone():
		r, ok = m.push(list, e.withSomes(e.somes()-1), slot{}, 1)
	}
	if !ok {
		return sp, exitStop
	}
	m.set(sp-1, r)
	return sp, pc
}

func opMapNew(m *machine, w uint32, sp, pc int) (int, int) {
	n := w >> 8
	if !m.alloc(8 + 16*uint64(n)) {
		return sp, exitStop
	}
	mp, ok := m.block(kindMapBuilt, n, n, 2)
	if !ok {
		return sp, exitStop
	}
	m.set(sp, mp)
	return sp + 1, pc
}

// opMapPut runs mapPut and mapPutOpt.
func opMapPut(m *machine, w uint32, sp, pc int) (int, int) {
	sp -= 2
	mp, k, v := m.get(sp-1), m.get(sp), m.get(sp+1)
	r, ok := slot{}, true
	switch {
	case mp.isError():
		r = mp
	case k.isError():
		r = k
	case v.isError():
		r = v
	case program.Opcode(w&0xff) == program.OpcodeMapPut:
		r, ok = m.push(mp, k, v, 2)
	case v.isNone():
		r, ok = m.push(mp, k.withMark(remove), emptySlot, 2)
	default:
		r, ok = m.push(mp, k, v.withSomes(v.somes()-1), 2)
	}
	if !ok {
		return sp, exitStop
	}
	m.set(sp-1, r)
	return sp, pc
}

func opMapPutAt(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	mp, v := m.get(sp-1), m.get(sp)
	switch {
	case mp.isError():
	case v.isError():
		m.set(sp-1, v)
	default:
		at := int(mp.b) + 1 + 2*int(w>>8)
		m.setSlot(at, m.r.p.consts[m.word(pc)])
		m.setSlot(at+1, v)
	}
	return sp, pc + 1
}

func opMapSeal(m *machine, _ uint32, sp, pc int) (int, int) {
	if mp := m.get(sp - 1); !mp.isError() {
		r, ok := m.seal(mp)
		if !ok {
			return sp, exitStop
		}
		m.set(sp-1, r)
	}
	return sp, pc
}

func opCall(m *machine, w uint32, sp, pc int) (int, int) {
	a := w >> 8
	b := program.Builtin(a & 0xff)
	n := int(arity[b])
	var args [4]slot
	for i := range n {
		args[i] = m.get(sp - n + i)
	}
	sp -= n - 1
	var r slot
	if e := firstError(args[:n]); e >= 0 {
		r = args[e]
	} else {
		hinted(program.OpcodeCall, a>>8, args[0])
		var ok bool
		if r, ok = m.call(b, args[:n]); !ok {
			return sp, exitStop
		}
	}
	m.set(sp-1, r)
	return sp, pc
}

func opMatches(m *machine, w uint32, sp, pc int) (int, int) {
	s := m.get(sp - 1)
	if s.isError() {
		return sp, pc
	}
	// A rule's param that is a pattern holds its regex's index.
	i := w >> 8
	if i&flag != 0 {
		i = uint32(m.get(m.locals + int(i&^flag)).b)
	}
	re := &m.r.p.regexes[i]
	if !m.pay((uint64(s.a()) + 1) * uint64(re.insts())) {
		return sp, exitStop
	}
	var buf [4]byte
	m.set(sp-1, boolSlot(re.match(m.text(s, &buf), m.region(regRegex))))
	return sp, pc
}

func opCallHost(m *machine, w uint32, sp, pc int) (int, int) {
	a := w >> 8
	host := a &^ flag
	n := m.r.p.hosts[host]
	sp -= n
	if e := m.firstErrorAt(sp, n); e >= 0 {
		m.set(sp, m.get(e))
		return sp + 1, pc + 1
	}
	m.paused = paused{pc: pc + 1, sp: sp, host: host, offset: uint32(m.word(pc)), args: n, stream: a&flag != 0}
	return sp, exitHost
}

func opCallDefine(m *machine, w uint32, sp, pc int) (int, int) {
	a, o := w>>8, m.r.out
	f, stream := a&^flag, a&flag != 0
	n := int(m.r.p.funcs[f].params)
	sp -= n
	if e := m.firstErrorAt(sp, n); e >= 0 {
		m.set(sp, m.get(e))
		return sp + 1, pc + 1
	}
	if uint32(m.records(regCalls, callCells))+1 >= o.depth {
		m.stop, m.pos = stopAt, uint32(m.word(pc))
		m.msg = "define calls nest more than " + strconv.FormatUint(uint64(o.depth), 10) + " deep"
		return sp, exitStop
	}
	mark := uint32(streamed)
	if !stream {
		o.held++
		mark = uint32(m.regs[regOut].used)
	}
	c, ok := m.pushRecord(regCalls, callCells)
	if !m.fail(ok) {
		return sp, exitStop
	}
	for i, x := range [5]uint32{m.fn, uint32(pc + 1), uint32(m.locals), uint32(sp), mark} {
		binary.LittleEndian.PutUint32(m.buf[c+4*i:], x)
	}
	return m.enter(f, sp)
}

func opExitIfError(m *machine, w uint32, sp, pc int) (int, int) {
	a := w >> 8
	if v := m.get(sp - 1); v.isError() || a&flag != 0 && v.mark()&1 == 0 && v.isNone() {
		sp -= int(a &^ flag)
		m.set(sp-1, v)
		return sp, m.word(pc)
	}
	return sp, pc + 1
}

func opText(m *machine, w uint32, sp, pc int) (int, int) {
	if !m.textOp(m.r.out, w>>8) {
		return sp, exitStop
	}
	return sp, pc
}

func opEmit(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	if !m.emit(m.r.out, program.Escaper(w>>8), m.get(sp), pc-1) {
		return sp, exitStop
	}
	return sp, pc
}

func opTest(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	c := m.get(sp)
	if c.isError() {
		return sp, m.failRender(c)
	}
	if c.is(false) {
		pc = int(w >> 8)
	}
	return sp, pc
}

func opBind(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	v := m.get(sp)
	if v.isError() {
		return sp, m.failRender(v)
	}
	m.set(m.locals+int(w>>8), v)
	return sp, pc
}

func opValue(m *machine, w uint32, sp, pc int) (int, int) {
	m.set(sp, m.r.values[w>>8])
	return sp + 1, pc
}

func opForInit(m *machine, w uint32, sp, pc int) (int, int) {
	sp--
	l := m.get(sp)
	if l.isError() {
		return sp, m.failRender(l)
	}
	m.startLoop(m.locals+int(w>>8), l)
	return sp, pc
}

func opForNext(m *machine, w uint32, sp, pc int) (int, int) {
	a := w >> 8
	r := m.locals + int(a&^flag)
	at := m.get(r + 1)
	if at.b == uint64(at.a()) {
		return sp, pc + 1
	}
	if !m.setNext(r+2, r, uint32(at.b)) {
		return sp, exitStop
	}
	if a&flag != 0 {
		m.set(r+3, intSlot(int64(at.b)))
	}
	m.set(r+1, slot{at.lo, at.b + 1})
	return sp, m.word(pc)
}

// failRender stops a render with the text of the error v, as the pc of its handler.
func (m *machine) failRender(v slot) int {
	m.stop, m.msg = stopRender, m.errorText(v)
	return exitStop
}

// opEnd ends a define call, or the render.
func opEnd(m *machine, _ uint32, sp, _ int) (int, int) {
	o := m.r.out
	last := m.records(regCalls, callCells) - 1
	if last < 0 {
		if !m.cut(o, true) {
			return sp, exitStop
		}
		return sp, exitDone
	}
	c := m.record(regCalls, callCells, last)
	var x [5]uint32
	for i := range x {
		x[i] = binary.LittleEndian.Uint32(m.buf[c+4*i:])
	}
	m.setUsed(regCalls, 16*callCells*last)
	s := strSlot(spaceText, 0, 0)
	if mark := x[4]; mark != streamed {
		// The bytes it wrote, paid for as written, are its result.
		o.held--
		if !m.alloc(8) {
			return sp, exitStop
		}
		n := m.regs[regOut].used - int(mark)
		if !m.fail(m.free(n)) {
			return sp, exitStop
		}
		start, from := m.top, 16*m.regs[regOut].at+int(mark)
		copy(m.buf[start:start+n], m.buf[from:from+n])
		m.commit(n)
		m.setUsed(regOut, int(mark))
		s = strSlot(spaceText, uint32(start), uint32(n))
	}
	m.resume(x[0], x[2])
	sp = int(x[3])
	m.set(sp, s)
	return sp + 1, int(x[1])
}

func opRule(m *machine, w uint32, sp, pc int) (int, int) {
	top := m.topCheck()
	if top.get(checkRead) == 0 {
		v, ok := m.read(0, top.get(checkNode), top.get(checkOff), false)
		if !ok {
			return sp, exitStop
		}
		m.set(m.locals, v)
		top.put(checkRead, 1)
	}
	this := m.get(m.locals)
	r := &m.r.p.rules[w>>8]
	c := m.pushCheck(uint32(pc), uint32(sp))
	c.put(checkK, top.get(checkK))
	c.put(checkStep, stepRule)
	c.put(checkNext, w>>8)
	next, start := m.enter(r.fn, sp)
	if start < 0 {
		return next, start
	}
	m.set(sp, this)
	for i, x := range r.args {
		m.set(sp+1+i, x)
	}
	return next, start
}

// opCheck runs the check of a field, of the payload of an option or of the target of a box. The last two
// take the frame of their value, as tail calls.
func opCheck(m *machine, w uint32, sp, pc int) (int, int) {
	top := m.topCheck()
	b := m.r.b
	n, off := &b.nodes[top.get(checkNode)], top.get(checkOff)
	c := &m.r.p.checks[w>>8]
	x := uint32(m.word(pc))
	pc++
	switch j := x >> 2; x & 3 {
	case 0:
		return m.enterCheck(c, off+b.fields[n.fields+j].offset, stepField|j, sp, pc)
	case 1:
		return m.enterCheck(c, off+b.fields[n.fields+j].offset, stepIndex|j, sp, pc)
	case 2:
		if disc(n, m.r.mems[0], off) != 1 {
			return sp, pc
		}
		return m.replaceCheck(top, c, off+n.align, 1)
	}
	return m.replaceCheck(top, c, u32At(m.r.mems[0], off), 0)
}

func opCheckCase(m *machine, w uint32, sp, pc int) (int, int) {
	top := m.topCheck()
	n, off := &m.r.b.nodes[top.get(checkNode)], top.get(checkOff)
	i, k := disc(n, m.r.mems[0], off), w>>8&^flag
	to := 0
	if i < k {
		to = m.word(pc + int(i))
	}
	pc += int(k)
	if to == 0 {
		return sp, pc
	}
	step := uint32(stepSame)
	if w>>8&flag == 0 {
		step = stepCase | i
	}
	return m.enterCheck(&m.r.p.checks[to-1], off+n.align, step, sp, pc)
}

// opEach runs the check of the first element. opCheckEnd goes on with the next, so the pc that the
// check returns to is that of the each.
func opEach(m *machine, w uint32, sp, pc int) (int, int) {
	top := m.topCheck()
	ptr, count := span(&m.r.b.nodes[top.get(checkNode)], m.r.mems[0], top.get(checkOff))
	if count == 0 {
		return sp, pc + 1
	}
	top.put(checkNext, 1)
	step := [3]uint32{stepIndex, stepKey, stepSame}[m.word(pc)]
	return m.enterCheck(&m.r.p.checks[w>>8], ptr, step, sp, pc-1)
}

func opCheckEnd(m *machine, _ uint32, _, _ int) (int, int) {
	c := m.topCheck()
	g := &m.regs[regChecks]
	if g.used == len(c) {
		g.used = 0
		return 0, exitDone
	}
	below := m.checkBelow()
	if k := below.get(checkK); k != c.get(checkK) {
		m.r.p = &m.r.b.programs[k]
	}
	sp, pc := m.leave(c)
	if w := uint32(m.word(pc)); program.Opcode(w&0xff) == program.OpcodeEach {
		x := &m.r.p.checks[w>>8]
		if m.nextElement(below, c, x) {
			// The next element takes the frame of the last, whose stack holds its func's slots.
			if x.k != below.get(checkK) {
				m.r.p = &m.r.b.programs[x.k]
			}
			return m.enter(x.fn, sp)
		}
		pc += 2
	}
	g.used -= len(c)
	return sp, pc
}
