package laze

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
)

// Interface is interface Index of Linked, which lists its interfaces in declaration order
// (laze spec/interface.md).
type Interface struct {
	Linked *Linked
	Index  uint32
}

// Interface returns the interface declared as name, or false if l declares none.
func (l *Linked) Interface(name string) (Interface, bool) {
	decl, ok := l.lookup(name)
	if !ok {
		return Interface{}, false
	}
	xs := l.Layout.At(offsets.LayoutInterfaces)
	lo, hi := uint32(0), xs.U32(4)
	for lo < hi {
		mid := lo + (hi-lo)/2
		switch n := xs.List(0).Index(mid, offsets.SizeofInterfaceDecl).U32(offsets.InterfaceDeclNode); {
		case n < decl:
			lo = mid + 1
		case n > decl:
			hi = mid
		default:
			return Interface{l, mid}, true
		}
	}
	return Interface{}, false
}

func (x Interface) decl() View {
	return x.Linked.Layout.At(offsets.LayoutInterfaces).List(0).Index(x.Index, offsets.SizeofInterfaceDecl)
}

// Name returns the interface's declaration name.
func (x Interface) Name() string {
	decls := x.Linked.Schema.At(offsets.SchemaDeclarations)
	return decls.List(0).Index(x.decl().U32(offsets.InterfaceDeclNode), offsets.SizeofDeclarationsEntry).Str(0).String()
}

// Package returns the package that declares the interface.
func (x Interface) Package() string { return x.Linked.Package() }

// Members returns the number of the interface's members.
func (x Interface) Members() uint32 { return x.decl().At(offsets.InterfaceDeclMembers).U32(4) }

// MemberName returns the name of member i.
func (x Interface) MemberName(i uint32) string { return x.member(i).Str(0).String() }

// Member returns the index of the member name, or false if the interface has none.
func (x Interface) Member(name string) (uint32, bool) {
	for i := range x.Members() {
		if x.member(i).Str(0).CompareString(name) == 0 {
			return i, true
		}
	}
	return 0, false
}

func (x Interface) member(i uint32) View {
	return x.decl().At(offsets.InterfaceDeclMembers).List(0).Index(i, offsets.SizeofMember).At(offsets.MemberName)
}

// MemberType returns the type of member i: a value member's type, or a func's result, or false
// for a func without one.
func (x Interface) MemberType(i uint32) (Type, bool) { return x.typeOf(x.member(i)) }

// typeOf is MemberType of the member m, and paramsOf its params.
func (x Interface) typeOf(m View) (Type, bool) {
	o := m.At(offsets.MemberType - offsets.MemberName)
	if o.U8(0) == 0 {
		return Type{}, false
	}
	return Type{x.Linked, o.U32(4)}, true
}

// Params returns the number of params of member i, which a value member has none of.
func (x Interface) Params(i uint32) uint32 { return paramsOf(x.member(i)).n }

func paramsOf(m View) List { return m.At(offsets.MemberParams - offsets.MemberName).List(0) }

// ParamName returns the name of param j of member i.
func (x Interface) ParamName(i, j uint32) string {
	return x.param(i, j).At(offsets.MemberParamName).Str(0).String()
}

// ParamType returns the type of param j of member i.
func (x Interface) ParamType(i, j uint32) Type {
	return Type{x.Linked, x.param(i, j).U32(offsets.MemberParamType)}
}

func (x Interface) param(i, j uint32) View {
	return paramsOf(x.member(i)).Index(j, offsets.SizeofMemberParam)
}

// Measure returns the bytes of the regions of x, a valid argument of type t, and those that they span, without the
// free bytes of its arena. For a scalar both are its size. It works in a, and fails with ErrTooLarge if a has no
// room.
func (t Type) Measure(a *Arena, x Arg) (size, span uint64, err error) {
	t = t.Deref()
	pass := t.Pass()
	if pass == PassBits {
		n := uint64(t.node().Size())
		return n, n, nil
	}
	v := validator{a: a.in(), low: math.MaxUint32, measure: true}
	v.arg(t, pass, x)
	return v.size, uint64(max(v.high, v.low) - v.low), v.err
}

// Hash returns the func hash of member i (laze spec/layout.md Func hash), 32 bytes of the layout.
func (x Interface) Hash(i uint32) []byte {
	return x.member(i).At(offsets.MemberHash - offsets.MemberName).bytes(0)[:32]
}

// Implementation is code that runs the members of one interface: host code, or an export of a
// template instance. Goroutines share one, so its methods must be safe for concurrent use.
type Implementation interface {
	// Interface returns the interface whose members it runs.
	Interface() Interface
	// Run runs member of Interface with args, one for each of its params, and returns its result: a
	// scalar's bits, or where in a the value is, each as an Arg's Bits hold it, or 0 for a func without a
	// result. Type.Result gives those of a value in memory.
	//
	// Only the func Call calls it, which guards what is in a, and checks args and the result. It adds the
	// result to a's values, and works in a. An error that is not a *CallError, ErrTooLarge or ErrCostLimit is
	// a call_failed with its text. The func may change args, but may not use them, or what is in them, after it
	// returns. Arg.Stream says what it may count on for a sink or a source.
	Run(ctx context.Context, a *Arena, member uint32, args []Arg) (uint64, error)
}

// Call calls member of impl with args in a, as Implementation says, and returns its result. It is how a call
// is made: by generated code, by a render, for a guest, and by code without generated code. It panics if member is
// not the index of a member of the interface.
//
// It checks args before impl runs, and the result after: a scalar with Type.ValidBits, and a value in memory as
// Validate does. The wrong number of arguments, or a value that is not one of its type, fails the call with a
// *CallError.
//
// While impl runs, it can't drop the values that a has. What it adds stays after the call, beside the
// result, until the caller calls Truncate or Reset. If it fails or panics, what it added is dropped, and so is what
// the caller's sinks added. The caller has at most the steps left that it had.
//
// A call allocates nothing, but the first at each depth in an arena.
func Call(ctx context.Context, a *Arena, impl Implementation, member uint32, args []Arg) (bits uint64, err error) {
	in := a.in()
	c := in.Enter()
	if c == nil {
		return 0, ErrTooLarge
	}
	defer in.Leave(c)
	x := impl.Interface()
	m := x.member(member)
	s := stateOf(c)
	defer s.end()
	if err := s.take(a, x, m, args); err != nil {
		return 0, err
	}
	bits, err = impl.Run(ctx, a, member, s.args[:s.n])
	if c.Err != nil {
		if err = c.Err; c.Refused && !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrCostLimit) {
			err = &CallError{Code: "refused", Err: err}
		}
	}
	if t, ok := x.typeOf(m); !ok {
		bits = 0
	} else if err == nil && !c.Checked {
		// It is one of the values, and not what a builder staged.
		in.Pop()
		values := Arena(*arena.Open(a.Bytes()))
		err = t.checkResult(a, Arg{Arena: &values, Bits: bits})
	}
	c.OK = err == nil
	return bits, err
}

// call is what a call keeps in its arena: the arguments as the func has them, of which there are n, and the sinks
// and the sources that it was given, of which there are k.
type call struct {
	args    [MaxParams]Arg
	streams [MaxParams]stream
	n, k    int
}

// stream is a sink or a source of a call, which is one of its fields.
type stream struct {
	w arena.Writer
	r arena.Reader
	v values
}

// values is the Values that a call was given, as its code has it. The values are of the type of. It drops them if to
// is nil.
type values struct {
	arena.Stream
	to Values
	of Type
}

func (s *values) Given() any { return s.to }

// Put checks x before the caller has it, as a call checks an argument. One that is not valid fails only the call that
// puts it.
func (s *values) Put(x Arg) error {
	return s.Use(func(a *arena.Arena) error {
		if err := Validate((*Arena)(a), Value{s.of, x}); err != nil {
			a.Call().Err = callFailed("a value that is not valid", ": ", err)
			return nil
		}
		return a.Run(func() error {
			if s.to == nil {
				return nil
			}
			return s.to.Put(x)
		})
	})
}

func stateOf(c *arena.Call) *call {
	s, ok := c.State.(*call)
	if !ok {
		s = new(call)
		c.State = s
	}
	return s
}

// take checks args, and keeps them for the member m of x, which runs in a.
func (s *call) take(a *Arena, x Interface, m View, args []Arg) error {
	params := paramsOf(m)
	name := func() string { return x.Name() + "." + m.Str(0).String() }
	if uint32(len(args)) != params.n {
		return &CallError{Code: "call_failed", Message: name() + " takes " + strconv.Itoa(int(params.n)) +
			" arguments, not " + strconv.Itoa(len(args))}
	}
	s.n = len(args)
	for j, arg := range args {
		p := params.Index(uint32(j), offsets.SizeofMemberParam)
		t := Type{x.Linked, p.U32(offsets.MemberParamType)}
		var err error
		switch pass := t.Pass(); pass {
		case PassSink, PassValues, PassSource:
			arg.Stream, err = s.give(a.in(), t, pass, arg.Stream)
		default:
			err = t.check(a, pass, arg)
		}
		if err != nil {
			return callFailed(name()+"'s argument "+p.Str(offsets.MemberParamName).String(), ": ", err)
		}
		s.args[j] = arg
	}
	return nil
}

// give returns the stream of the call in a for x, the argument of a param of type t that passes as pass. A stream of
// a call further out is passed on as a copy, which ends with this call as any other.
func (s *call) give(a *arena.Arena, t Type, pass Pass, x any) (any, error) {
	to := &s.streams[s.k]
	s.k++
	switch pass {
	case PassSink:
		if old, ok := x.(*arena.Writer); ok && old.In(a) {
			to.w = *old
			return &to.w, nil
		}
		if w, ok := x.(io.Writer); ok {
			to.w = arena.Writer{Stream: a.NewStream(), To: w}
			return &to.w, nil
		}
	case PassSource:
		if old, ok := x.(*arena.Reader); ok && old.In(a) {
			to.r = *old
			return &to.r, nil
		}
		if r, ok := x.(io.Reader); ok {
			to.r = arena.Reader{Stream: a.NewStream(), From: r}
			return &to.r, nil
		}
	case PassValues:
		if old, ok := x.(*values); ok && old.In(a) {
			to.v = *old
			return &to.v, nil
		}
		if v, ok := x.(Values); ok || x == nil {
			to.v = values{a.NewStream(), v, t.Elem()}
			return &to.v, nil
		}
	}
	return nil, errNotType
}

// end drops what s keeps, so that the sinks and the sources of the call take and give nothing more.
func (s *call) end() {
	for j := range s.n {
		s.args[j] = Arg{}
	}
	for j := range s.k {
		s.streams[j] = stream{}
	}
	s.n, s.k = 0, 0
}

// These are why an argument or a result that is not a value in memory fails a call.
var (
	errNotType  = errors.New(" is not of its type")
	errNotValue = errors.New(" is not a value of its type")
)

// checkResult returns nil if x is a result of a call of type t, or the error of the call. It works in a.
func (t Type) checkResult(a *Arena, x Arg) error {
	if err := t.check(a, t.Pass(), x); err != nil {
		return callFailed("the result", " is not valid: ", err)
	}
	return nil
}

// Result returns the bits of x, a value of type t in memory, as the result of the call that runs in a. If x is not one
// of a's values, as an argument may not be, it is checked where it is and copied to them. An error is that of the
// call. It panics if x is of no arena, as a handle of an allocation that failed is.
func (t Type) Result(a *Arena, x Arg) (uint64, error) {
	switch {
	case x.Arena == nil:
		panic(noArena)
	case x.Arena == a && uint32(x.Bits) < a.Len():
		return x.Bits, nil
	}
	if err := t.checkResult(a, x); err != nil {
		return 0, err
	}
	x, err := t.Copy(a, x)
	return x.Bits, err
}

// check returns nil if x is a value of the data type t, which passes as pass, or why it isn't: errNotType,
// errNotValue, or the error of Validate. It works in a.
func (t Type) check(a *Arena, pass Pass, x Arg) error {
	switch {
	case pass == PassBits:
		if !t.ValidBits(x.Bits) {
			return errNotValue
		}
	case x.Arena != nil:
		v := validator{a: a.in()}
		v.arg(t.Deref(), pass, x)
		return v.err
	case pass == PassPlace || x.List().n != 0:
		return errNotType
	}
	return nil
}

// callFailed returns the error of a call that has the value what, which check fails with err. sep is what comes
// before why it is not valid.
func callFailed(what, sep string, err error) error {
	switch err {
	case ErrTooLarge:
		return err
	case errNotType, errNotValue:
		sep = ""
	}
	return &CallError{Code: "call_failed", Message: what + sep + err.Error()}
}

// Pass is how a value of a type passes in a call, as an Arg holds it.
type Pass uint8

const (
	// PassBits is a number, bool, char, enum or flags type, by its bits.
	PassBits Pass = iota
	// PassPlace is a record, a tuple, a variant, a result, an option or a list with len, by its place, or a
	// box, by the place of the value it holds.
	PassPlace
	// PassRange is a string, a trusted type, any other list or a map, by its handle.
	PassRange
	// PassSink is a sink of u8 or of a trusted type, where the func writes bytes or text.
	PassSink
	// PassValues is a sink of a data type, where the func writes values.
	PassValues
	// PassSource is a source of u8 or of a trusted type, from which the func reads bytes or text.
	PassSource
)

// Pass returns how a value of t passes in a call.
func (t Type) Pass() Pass {
	t = t.Deref()
	n := t.node()
	switch k := n.Kind(); {
	case k <= offsets.KindChar || k == offsets.KindEnum || k == offsets.KindFlags:
		return PassBits
	case isText(k), k == offsets.KindList && n.Len() == 0, k == offsets.KindMap:
		return PassRange
	case k == offsets.KindSink:
		if e := t.child(n.Elem()).node().Kind(); e == offsets.KindU8 || e == offsets.KindTrusted {
			return PassSink
		}
		return PassValues
	case k == offsets.KindSource:
		return PassSource
	}
	return PassPlace
}

// MaxParams is the most params of a func.
const MaxParams = 16

// Arg is a value as a call passes it: an argument, what a sink takes, or the value of a Value. Its type says how it
// passes.
type Arg struct {
	// Arena is what a value in memory is in.
	Arena *Arena
	// Bits are a scalar: an integer in the low bits, the others ignored, a float's bits, 1 or 0 for a bool,
	// a char's scalar value, the index of an enum's case or the bits of flags. For a value in memory they
	// are its offset, and for a PassRange its length in the high 32 bits, as View.Arg and List.Arg give them.
	Bits uint64
	// Stream is the io.Writer of a PassSink, the Values of a PassValues, where nil drops them, or the
	// io.Reader of a PassSource. A piece of text that is written or read may end inside a character.
	//
	// The caller gives its own, and the func gets one that leads there. The func may count on this:
	//
	//   - The caller gets a write in pieces of at most 16 KiB, and a value only if it is valid.
	//   - The caller's code runs as a call. What it adds to the arena is the caller's, and the func can't drop it.
	//   - The first error is final. Each later use of a sink or a source fails with it, and so does the call, whatever
	//     the func returns: as a *CallError of the code refused, but for ErrTooLarge and ErrCostLimit. So the func
	//     returns at the first error, and has nothing to undo.
	//   - The func may pass it on to a func that it calls, but may not keep it. Once Run has returned, a use fails, or
	//     goes to a stream of a later call in the arena.
	Stream any
}

// WRAP returns x. With it, the func of ValuesFunc can take an Arg.
func (Arg) WRAP(x Arg) Arg { return x }

// Arg returns v, the place of a value that is a PassPlace, as a call passes it.
func (v View) Arg() Arg { return Arg{Arena: v.Arena, Bits: uint64(v.Offset)} }

// Arg returns the list or map l as a call passes it.
func (l List) Arg() Arg { return Arg{Arena: l.arena, Bits: uint64(l.ptr) | uint64(l.n)<<32} }

// Arg returns the string s as a call passes it.
func (s String) Arg() Arg { return List(s).Arg() }

// WRAP returns the string x. With it, the func of ValuesFunc can take a String.
func (String) WRAP(x Arg) String { return String(x.List()) }

// View returns the place of x, a PassPlace.
func (x Arg) View() View { return View{x.Arena, uint32(x.Bits)} }

// List returns the handle of x, a PassRange. The handle of text converts to a String.
func (x Arg) List() List { return List{x.Arena, uint32(x.Bits), uint32(x.Bits >> 32)} }

// Bool returns the bits of v, as an Arg holds them.
func Bool(v bool) uint64 {
	if v {
		return 1
	}
	return 0
}

// Values is a sink of values, where a func writes values of a data type.
type Values interface {
	// Put takes one whole value, which is valid until Put returns. An error refuses the value, and the call
	// then fails, as Arg.Stream says. So does a call that puts a value that is not valid.
	Put(x Arg) error
}

// ValuesFunc returns f as a sink of values, which calls f with each. T is the generated type of the values, String for
// strings, or Arg for any type. Nothing checks that T is their type.
//
//	reports := laze.ValuesFunc(func(r lazehtml.Report) error {
//		log.Print(r)
//		return nil
//	})
func ValuesFunc[T interface{ WRAP(Arg) T }](f func(v T) error) Values { return valuesFunc[T](f) }

type valuesFunc[T interface{ WRAP(Arg) T }] func(v T) error

func (f valuesFunc[T]) Put(x Arg) error {
	var t T
	return f(t.WRAP(x))
}

// At returns the value of type t at v, the place of a field, an element or a payload in a valid value. Open is At for
// bytes that nothing has checked.
func (t Type) At(v View) Value {
	d := t.Deref()
	n := d.node()
	switch d.Pass() {
	case PassPlace:
		if n.Kind() == offsets.KindBox {
			v = v.Deref()
		}
		return Value{t, v.Arg()}
	case PassRange:
		return Value{t, v.List(0).Arg()}
	}
	var bits uint64
	switch n.Size() {
	case 1:
		bits = uint64(v.U8(0))
	case 2:
		bits = uint64(v.U16(0))
	case 4:
		bits = uint64(v.U32(0))
	default:
		bits = v.U64(0)
	}
	if n.Kind().Signed() {
		shift := 64 - 8*n.Size()
		bits = uint64(int64(bits<<shift) >> shift)
	}
	return Value{t, Arg{Bits: bits}}
}

// ValidBits reports whether bits, an argument or a result of the scalar type t as an Arg's Bits hold one, are a
// value of t: 0 or 1 for a bool, a Unicode scalar value for a char, the index of a case for an enum, and no bit
// past the last flag for flags. An integer takes the low bits, and any bits are a float.
func (t Type) ValidBits(bits uint64) bool { return badBits(t.Deref().node(), bits) == "" }

// badBits returns the code of a ValidateError for bits, or "" if they are a value of the scalar type of n.
func badBits(n *offsets.Node, bits uint64) string {
	switch k := n.Kind(); {
	case k == offsets.KindBool && bits > 1:
		return "bad_bool"
	case k == offsets.KindChar && (bits > unicode.MaxRune || bits >= 0xd800 && bits <= 0xdfff):
		return "bad_char"
	case k == offsets.KindEnum && bits >= uint64(n.Labels()):
		return "bad_discriminant"
	case k == offsets.KindFlags && bits>>n.Labels() != 0:
		return "bad_flags"
	}
	return ""
}

// CallError is why a call failed, if not for want of memory or steps, which are ErrTooLarge and ErrCostLimit.
// Code is "call_failed", "busy" or "refused". Message says more of a call_failed. Err is the error of the
// caller's sink or source for a refused, which errors.Is and errors.As find.
type CallError struct {
	Code    string
	Message string
	Err     error
}

func (e *CallError) Error() string {
	switch {
	case e.Code == "call_failed":
		return "call_failed: " + e.Message
	case e.Code == "refused" && e.Err != nil:
		return "refused: " + e.Err.Error()
	}
	return e.Code
}

func (e *CallError) Unwrap() error { return e.Err }

// Need is an interface that a unit imports, and the members of it that the unit uses.
type Need struct {
	Interface Interface
	Members   []uint32
}

// Bound is the implementation that Bind found for a Need, and the index in its interface of each
// member that the need uses, in the need's order.
type Bound struct {
	Implementation Implementation
	Members        []uint32
}

// BindError is why Bind failed. Code is "missing_interface", "duplicate_interface",
// "unused_interface", "missing_func" or "incompatible_func"
// (laze spec/interface.md Instantiate). Member is set for missing_func and incompatible_func.
type BindError struct {
	Code, Package, Interface, Member string
}

func (e *BindError) Error() string {
	s := e.Code + ": " + e.Package + " " + e.Interface
	if e.Member != "" {
		s += "." + e.Member
	}
	return s
}

// Bind matches the interfaces that a unit imports to the implementations given, and finds the
// members it uses in them (laze spec/interface.md Instantiate). The result is in the order of
// imports. An import takes the one implementation whose interface has the same package name,
// compatibility line and name. Each member that it uses must be in that interface, with an equal
// func hash. A failure is a *BindError.
func Bind(imports []Need, given []Implementation) ([]Bound, error) {
	used := make([]bool, len(given))
	bound := make([]Bound, 0, len(imports))
	for _, need := range imports {
		want := need.Interface
		key, name := lineOf(want.Package()), want.Name()
		fail := func(code, member string) error {
			return &BindError{code, want.Package(), name, member}
		}
		found := -1
		for i, g := range given {
			x := g.Interface()
			if lineOf(x.Package()) != key || x.Name() != name {
				continue
			}
			if found >= 0 {
				return nil, fail("duplicate_interface", "")
			}
			found = i
		}
		if found < 0 {
			return nil, fail("missing_interface", "")
		}
		used[found] = true
		impl := given[found]
		theirs := impl.Interface()
		members := make([]uint32, len(need.Members))
		for k, m := range need.Members {
			mine := want.MemberName(m)
			j, ok := theirs.Member(mine)
			if !ok {
				return nil, fail("missing_func", mine)
			}
			if !bytes.Equal(theirs.Hash(j), want.Hash(m)) {
				return nil, fail("incompatible_func", mine)
			}
			members[k] = j
		}
		bound = append(bound, Bound{impl, members})
	}
	if i := slices.Index(used, false); i >= 0 {
		x := given[i].Interface()
		return nil, &BindError{"unused_interface", x.Package(), x.Name(), ""}
	}
	return bound, nil
}

// line is the key a build selects a package by: its name, and the compatibility line of its
// version, the place of the version's first nonzero number and that number. A package without a
// version has place -1.
type line struct {
	name       string
	place, num int
}

// lineOf returns the line of package, a name with an optional @major.minor.patch, which has
// passed its rule. 0.0.0 is a line of its own.
func lineOf(pkg string) line {
	name, version, ok := strings.Cut(pkg, "@")
	if !ok {
		return line{name, -1, 0}
	}
	parts := strings.SplitN(version, ".", 3)
	for i, p := range parts {
		n, _ := strconv.Atoi(p)
		if n != 0 || i == 2 {
			return line{name, i, n}
		}
	}
	panic("laze: a version has three numbers")
}
