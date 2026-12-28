package laze

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"laze.build/laze/internal/offsets"
)

// MaxHeight is the greatest height of an instance, which is 1 more than that of its highest
// implementation. So calls between instances nest at most 16 deep.
const MaxHeight = 16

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
	xs := l.Layout.At(offsets.Interfaces)
	lo, hi := uint32(0), xs.U32(4)
	for lo < hi {
		mid := lo + (hi-lo)/2
		switch n := xs.List(0).Index(mid, offsets.SizeofInterface).U32(offsets.InterfaceNode); {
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
	return x.Linked.Layout.At(offsets.Interfaces).List(0).Index(x.Index, offsets.SizeofInterface)
}

// Name returns the interface's declaration name.
func (x Interface) Name() string {
	decls := x.Linked.Schema.At(offsets.SchemaDecls)
	return decls.List(0).Index(x.decl().U32(offsets.InterfaceNode), offsets.SizeofDecl).Str(0).String()
}

// Package returns the package that declares the interface.
func (x Interface) Package() string { return x.Linked.Package() }

// Members returns the number of the interface's members.
func (x Interface) Members() uint32 { return x.decl().At(offsets.InterfaceMembers).U32(4) }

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
	return x.decl().At(offsets.InterfaceMembers).List(0).Index(i, offsets.SizeofMember).At(offsets.MemberName)
}

// MemberType returns the type of member i: a value member's type, or a func's result, or false
// for a func without one.
func (x Interface) MemberType(i uint32) (Type, bool) {
	o := x.member(i).At(offsets.MemberType - offsets.MemberName)
	if o.U8(0) == 0 {
		return Type{}, false
	}
	return Type{x.Linked, o.U32(4)}, true
}

// Params returns the number of params of member i, which a value member has none of.
func (x Interface) Params(i uint32) uint32 {
	return x.member(i).At(offsets.MemberParams - offsets.MemberName).U32(4)
}

// ParamName returns the name of param j of member i.
func (x Interface) ParamName(i, j uint32) string {
	return x.param(i, j).At(offsets.ParamName).Str(0).String()
}

// ParamType returns the type of param j of member i.
func (x Interface) ParamType(i, j uint32) Type {
	return Type{x.Linked, x.param(i, j).U32(offsets.ParamType)}
}

func (x Interface) param(i, j uint32) View {
	return x.member(i).At(offsets.MemberParams-offsets.MemberName).List(0).Index(j, offsets.SizeofParam)
}

// CheckArgs checks that args are those of member i, as an implementation does before it runs it:
// one for each param, each of the ArgKind of its type, a scalar that CheckScalar takes, text that is
// UTF-8, and a value that is valid, which it validates with work as its work arena. A failure is a
// *CallError: too_large if work has no room, and call_failed otherwise.
func (x Interface) CheckArgs(i uint32, args []Arg, work *Arena) error {
	if uint32(len(args)) != x.Params(i) {
		return errArgs
	}
	for j, a := range args {
		t := x.ParamType(i, uint32(j))
		if a.Kind != t.ArgKind() {
			return errArgs
		}
		var err error
		switch a.Kind {
		case ArgScalar:
			if err := t.CheckScalar(a.Bits); err != nil {
				return err
			}
		case ArgText:
			if !utf8.Valid(a.Bytes) {
				return errText
			}
		case ArgValue, ArgList, ArgBox:
			err = t.validateArg(a, work)
		}
		if err != nil {
			return argError(err)
		}
	}
	return nil
}

// validateArg validates a, an argument of type t in memory, as Validate does.
func (t Type) validateArg(a Arg, work *Arena) error {
	x := validatorOf(work.in(), nil)
	switch t = t.Deref(); a.Kind {
	case ArgList:
		x.list(t, a.List.arena.Bytes(), a.List.ptr, a.List.n)
	case ArgBox:
		x.validate(t.child(t.node().elem()), a.Value.Arena.Bytes(), a.Value.Offset)
	default:
		x.validate(t, a.Value.Arena.Bytes(), a.Value.Offset)
	}
	return x.err
}

// argError returns the *CallError of err, why the validation of an argument failed.
func argError(err error) error {
	if e, ok := err.(*ValidateError); ok {
		return &CallError{Code: "call_failed", Message: "an argument is not valid: " + e.Error()}
	}
	return &CallError{Code: "too_large"}
}

// contained is valid.Contained of a, an argument of type t of kind ArgValue, ArgList or ArgBox.
func (t Type) contained(a Arg, work, dst *Arena) (*Arena, error) {
	from := a.Value.Arena
	if a.Kind == ArgList {
		from = a.List.arena
	}
	at := View{from, Reserved}
	whole := a.Kind == ArgValue && a.Value == at ||
		a.Kind == ArgList && from.Len() >= Reserved+8 && at.List(0) == a.List ||
		a.Kind == ArgBox && from.Len() >= Reserved+4 && at.Deref() == a.Value
	var err error
	if whole {
		var contained bool
		if contained, err = isContained(t.Linked, t.Index, from.Bytes(), Reserved, work.in()); contained {
			return from, nil
		}
	} else {
		err = t.validateArg(a, work)
	}
	if e, ok := err.(*ValidateError); err != nil && !(ok && e.Code == "overlap") {
		return nil, argError(err)
	}
	dst.Reset()
	if !t.copyArg(dst, a) {
		return nil, &CallError{Code: "too_large"}
	}
	return dst, nil
}

// errArgs is the error of arguments that are not those of the member.
var errArgs = &CallError{Code: "call_failed", Message: "the arguments are not those of the member"}

var errText = &CallError{Code: "call_failed", Message: "an argument is not valid: text that is not UTF-8"}

// Hash returns the func hash of member i (laze spec/layout.md Func hash), 32 bytes of the layout.
func (x Interface) Hash(i uint32) []byte {
	return x.member(i).At(offsets.MemberHash - offsets.MemberName).bytes(0)[:32]
}

// Implementation is code that runs the members of one interface: host code, or an export of a
// template instance. Goroutines share one, so its methods must be safe for concurrent use.
type Implementation interface {
	// Interface returns the interface whose members it runs.
	Interface() Interface
	// Height returns how many instances its calls pass through: 0 for host code, and an
	// instance's height for one of its exports.
	Height() uint32
	// Call runs member of Interface with args, one for each of its params. A value member takes
	// none. It validates each argument of kind ArgValue, ArgList or ArgBox that it reads. Callers use
	// the func Call, which calls it. args are valid only during the call.
	//
	// The result is a scalar, as Arg.Bits holds one, or 0 for a func without a result. Call adds a
	// result in memory to the arena, and returns its offset there. It may use the arena's free space
	// while it runs, and the arena may hold the arguments. An error that is not a *CallError fails the
	// call with its text, as call_failed. A func stops at the first error of a sink or a source, and
	// returns it. The caller then discards what the func wrote.
	//
	// Host code may ignore o, whose Spent is already zero.
	Call(ctx context.Context, a *Arena, member uint32, args []Arg, o CallOptions) (uint64, error)
}

// ArgKind is how a value of a type passes in a call.
type ArgKind uint8

const (
	// ArgScalar is a number, bool, char, enum or flags type, as 64 bits: an integer's value,
	// sign-extended, a float's bits, 1 or 0 for a bool, a char's scalar value, the index of an
	// enum's case or the bits of flags.
	ArgScalar ArgKind = iota
	// ArgText is a string or a trusted type.
	ArgText
	// ArgBytes is a list of u8 without len.
	ArgBytes
	// ArgValue is a record, a tuple, a variant, a result, an option or a list with len, in memory.
	ArgValue
	// ArgList is any other list, or a map, by its handle.
	ArgList
	// ArgBox is a box, by the value it holds.
	ArgBox
	// ArgSink is a sink of u8 or of a trusted type, where the func writes bytes or text.
	ArgSink
	// ArgValues is a sink of a data type, where the func writes values.
	ArgValues
	// ArgSource is a source of u8 or of a trusted type, from which the func reads bytes or text.
	ArgSource
)

// String returns the kind's name, such as "scalar".
func (k ArgKind) String() string {
	return [...]string{"scalar", "text", "bytes", "value", "list", "box", "sink", "values", "source"}[k]
}

// ArgKind returns how a value of t passes in a call.
func (t Type) ArgKind() ArgKind {
	t = t.Deref()
	n := t.node()
	elem := func() uint8 { return Type{t.Linked, n.elem()}.Deref().node().kind() }
	switch k := n.kind(); {
	case k <= kindChar || k == kindEnum || k == kindFlags:
		return ArgScalar
	case isText(k):
		return ArgText
	case k == kindList && n.length() == 0 && elem() == kindU8:
		return ArgBytes
	case k == kindList && n.length() == 0 || k == kindMap:
		return ArgList
	case k == kindBox:
		return ArgBox
	case k == kindSink:
		if e := elem(); e == kindU8 || e == kindTrusted {
			return ArgSink
		}
		return ArgValues
	case k == kindSource:
		return ArgSource
	}
	return ArgValue
}

// CheckScalar returns nil if bits, an argument or a result of type t as Arg.Bits holds one, are a
// value of t: 0 or 1 for a bool, a Unicode scalar value for a char, and the index of a case for an
// enum. An integer takes the low bits, and any bits are a float or flags. Otherwise it fails
// call_failed with a *CallError.
func (t Type) CheckScalar(bits uint64) error {
	n := t.Deref().node()
	ok := true
	switch n.kind() {
	case kindBool:
		ok = bits <= 1
	case kindChar:
		ok = bits <= unicode.MaxRune && (bits < 0xd800 || bits > 0xdfff)
	case kindEnum:
		ok = bits < uint64(n.labels())
	}
	if ok {
		return nil
	}
	return &CallError{Code: "call_failed", Message: "0x" + strconv.FormatUint(bits, 16) + " is not a value of its type"}
}

// Arg is an argument of a call. Kind says which of its fields holds it.
type Arg struct {
	Kind ArgKind
	// Bits holds an ArgScalar.
	Bits uint64
	// Bytes holds an ArgText's UTF-8 or an ArgBytes. It is valid only during the call.
	Bytes []byte
	// Value holds an ArgValue, or the value that an ArgBox holds.
	Value View
	// List holds an ArgList: a list's elements, or a map's entries.
	List List
	// Sink holds an ArgSink. A piece of text that is written may end inside a character.
	Sink io.Writer
	// Values holds an ArgValues.
	Values Values
	// Source holds an ArgSource. A piece of text that is read may end inside a character.
	Source io.Reader
}

// Values is a sink of values, where a func writes values of a data type.
type Values interface {
	// Put takes one whole value. The view is valid until Put returns. An error refuses the value,
	// and the func then fails.
	Put(v View) error
}

// ValuesFunc is a func as Values.
type ValuesFunc func(v View) error

// Put calls f.
func (f ValuesFunc) Put(v View) error { return f(v) }

// CallOptions are the options of a call. The zero value is what a generated client uses.
type CallOptions struct {
	// Limits, if not nil, are the limits of the call, at which a template instance stops. If nil, it
	// stops at its own (lazeprogram.Export.Limits). Host code and wasm are not counted.
	Limits *Limits
	// Spent, if not nil, is set to what a template instance spent on the call, also if it failed, and
	// to zero for host code and wasm.
	Spent *Spent
}

// maxParams is the most params of a func, as each takes at least one of its 16 core params
// (laze spec/abi.md Signature).
const maxParams = 16

// argFrame holds the arguments of a call in progress, or is free.
type argFrame struct {
	args [maxParams]Arg
	of   *Arena    // the arena whose calls use it
	next *argFrame // the next free frame
}

// Call calls member of impl with args, as a generated client does. It returns the scalar, or the offset
// of a result in memory, which it adds to the arena. A call that fails adds nothing.
//
// Earlier results stay until the caller resets the arena. The implementation may make calls of its own
// in the same arena. During the call, resetting the arena panics, and so does truncating it below its
// Len at the start. Call panics if args are more than 16, the most params of a func.
//
// The first call in an arena allocates room for its arguments, which later calls use again.
func Call(ctx context.Context, impl Implementation, a *Arena, member uint32, args []Arg, o CallOptions) (uint64, error) {
	if o.Spent != nil {
		*o.Spent = Spent{}
	}
	in := a.in()
	// An argument of an interface's method escapes, so args would be allocated for each call. They are
	// copied to a frame that the arena keeps. A call that this one makes in the arena takes another, and
	// so does one in a copy of the arena.
	f, _ := in.Frame.(*argFrame)
	if f == nil || f.of != a {
		f = &argFrame{of: a}
	}
	in.Frame = f.next
	held := f.args[:len(args)]
	copy(held, args)
	n, top, outer, ok := in.Len(), in.TopLen(), in.Hold(), false
	defer func() {
		clear(held)
		f.next, _ = in.Frame.(*argFrame)
		in.Frame = f
		in.Release(outer)
		if !ok {
			in.TruncateTop(top) // the elements of a builder that impl left open
			in.Rewind(n)
		}
	}()
	r, err := impl.Call(ctx, a, member, held, o)
	ok = err == nil
	return r, err
}

// CallError is why a call failed. Code is "call_failed", "too_large", "busy", "refused",
// "cost_limit" or "memory_limit". Message says more of a call_failed. Err, if not nil, is the cause,
// which errors.Is and errors.As find: the error of the caller's sink or source for a call that is
// refused, and a *lazeprogram.RenderError for one that a template instance failed, which holds a
// Limit if it went past one.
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
// "unused_interface", "missing_func", "incompatible_func" or "instance_height"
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
		if impl.Height() >= MaxHeight {
			return nil, fail("instance_height", "")
		}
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
