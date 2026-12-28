package laze

import (
	"bytes"
	"context"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"laze.build/laze/internal/arena"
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
// UTF-8, and a value that Validate takes. A failure is a *CallError: too_large if work has no room, and
// call_failed otherwise.
func (x Interface) CheckArgs(work *Work, i uint32, args []Arg) error {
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
			_, err = t.ValidateArg(work, a)
		}
		if err != nil {
			return argError(err)
		}
	}
	return nil
}

// Extent is the memory that a valid value takes.
type Extent struct {
	// Size is the bytes of its regions, as Validate returns it.
	Size uint64
	// Span is the bytes from the start of its lowest region to the end of its highest.
	Span uint64
}

// ValidateArg validates a, an argument of type t that is an ArgValue, an ArgList or an ArgBox, as Validate
// does a value.
func (t Type) ValidateArg(work *Work, a Arg) (Extent, error) {
	x := work.walk()
	x.arg(t, a)
	if x.err != nil {
		return Extent{}, x.err
	}
	return x.extent(), nil
}

// MeasureArg returns the extent of a, which ValidateArg took. It uses no memory of work.
func (t Type) MeasureArg(work *Work, a Arg) Extent {
	x := work.walk()
	x.measure = true
	x.arg(t, a)
	return x.extent()
}

// arg walks a, an argument of type t in memory.
func (v *validator) arg(t Type, a Arg) {
	switch t = t.Deref(); a.Kind {
	case ArgList:
		v.list(t, a.List.arena.Bytes(), a.List.ptr, a.List.n)
	case ArgBox:
		v.validate(t.child(t.node().elem()), a.Value.Arena.Bytes(), a.Value.Offset)
	default:
		v.validate(t, a.Value.Arena.Bytes(), a.Value.Offset)
	}
}

// argError returns the *CallError of err, why the validation of an argument failed.
func argError(err error) error {
	if e, ok := err.(*ValidateError); ok {
		return &CallError{Code: "call_failed", Message: "an argument is not valid: " + e.Error()}
	}
	return &CallError{Code: "too_large", Err: err}
}

// ContainArg validates a, as ValidateArg does, and returns an arena that holds a and nothing else: a
// contained value (laze spec/layout.md Contained values), which can leave the process as its bytes. It is
// a's own arena if that holds nothing else. Otherwise, or if a shares memory, it is to, which becomes the
// arena of a copy at the start of work.Memory. ContainArg takes the bytes of the copy from Memory, and the
// caller gives them back. It fails with ErrTooLarge if Memory has no room.
func (t Type) ContainArg(work *Work, a Arg, to *Arena) (*Arena, error) {
	from := a.Value.Arena
	if a.Kind == ArgList {
		from = a.List.arena
	}
	at := View{from, Reserved}
	whole := a.Kind == ArgValue && a.Value == at ||
		a.Kind == ArgList && from.Len() >= Reserved+8 && at.List(0) == a.List ||
		a.Kind == ArgBox && from.Len() >= Reserved+4 && at.Deref() == a.Value
	x := work.walk()
	if whole {
		// The walk is of all that from holds: an argument that is a list or a box with its header.
		x.validate(t, from.Bytes(), Reserved)
		if x.err == nil && x.zeroElsewhere(from.Bytes()) {
			return from, nil
		}
	} else {
		x.arg(t, a)
	}
	if e, ok := x.err.(*ValidateError); ok && e.Code == "overlap" {
		// A copy of a value that shares memory shares none, and may be too large to send.
		x = work.walk()
		x.shares = true
		x.arg(t, a)
	}
	if x.err != nil {
		return nil, x.err
	}
	*to = Arena(arena.Over(work.Memory))
	if !t.copyArg(to, a) {
		return nil, ErrTooLarge
	}
	// The copy does not grow into what it left.
	to.in().Seal()
	work.Memory = work.Memory[to.Len():]
	return to, nil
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
	// Call runs member of Interface. args has one Arg for each of its params, and none for a value
	// member. Call writes the result to out, a zero value of the member's type that the caller made,
	// and adds what it points to to out's arena. out is the zero View for a func without a result.
	//
	// It is called through the func Call. It checks args with Interface.CheckArgs, or as it does, and
	// works in work. args are valid only during the call. A func stops at the first error of a sink or a
	// source, and returns it. If a call fails, the caller discards what it wrote, also to out. An error
	// that is not a *CallError, ErrTooLarge or a Limit is a call_failed with its text.
	Call(ctx context.Context, work *Work, member uint32, args []Arg, out View) error
}

// ArgKind is how a value of a type passes in a call.
type ArgKind uint8

const (
	// ArgScalar is a number, bool, char, enum or flags type, as 64 bits: an integer in the low bits,
	// the others ignored, a float's bits, 1 or 0 for a bool, a char's scalar value, the index of an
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

// Bits returns the scalar of type t at v, as Arg.Bits holds it.
func (t Type) Bits(v View) uint64 {
	n := t.Deref().node()
	var bits uint64
	switch n.size() {
	case 1:
		bits = uint64(v.U8(0))
	case 2:
		bits = uint64(v.U16(0))
	case 4:
		bits = uint64(v.U32(0))
	default:
		bits = v.U64(0)
	}
	if isSigned(n.kind()) {
		shift := 64 - 8*n.size()
		bits = uint64(int64(bits<<shift) >> shift)
	}
	return bits
}

// PutBits writes the scalar of type t whose Arg.Bits are bits at v. It fails as CheckScalar does.
func (t Type) PutBits(v View, bits uint64) error {
	if err := t.CheckScalar(bits); err != nil {
		return err
	}
	switch t.Deref().node().size() {
	case 1:
		v.PutU8(0, uint8(bits))
	case 2:
		v.PutU16(0, uint16(bits))
	case 4:
		v.PutU32(0, uint32(bits))
	default:
		v.PutU64(0, bits)
	}
	return nil
}

// CheckScalar returns nil if bits, an argument or a result of type t as Arg.Bits holds one, are a
// value of t: 0 or 1 for a bool, a Unicode scalar value for a char, the index of a case for an enum,
// and no bit past the last flag for flags. An integer takes the low bits, and any bits are a float.
// Otherwise it fails call_failed with a *CallError.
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
	case kindFlags:
		ok = bits>>n.labels() == 0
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
	// Sink holds an ArgSink or an ArgValues. A func writes to its address, and passes that on, so that
	// the sink counts every byte. A piece of text that is written may end inside a character.
	Sink Sink
	// Source holds an ArgSource. A piece of text that is read may end inside a character.
	Source io.Reader
}

// Sink is where a func writes: bytes or text for an ArgSink, and values for an ArgValues. It takes nothing
// after its first error.
type Sink struct {
	// Writer takes what Write writes, and Values what Put puts. The one of the argument's kind is set. A nil
	// Values drops what is put.
	Writer io.Writer
	Values Values
	// Left is the most bytes that Write still takes.
	Left uint64
	// Err is the first error: that of Writer or Values, or OutputLimit.
	Err error
	// work is that of the call whose argument the sink is, which Writer and Values run in.
	work *Work
}

// MakeSink returns a sink that writes to w, however many bytes.
func MakeSink(w io.Writer) Sink { return Sink{Writer: w, Left: math.MaxUint64} }

// maxWrite is the most bytes of one write to a Sink's Writer.
const maxWrite = 16 << 10

// Write writes b to s.Writer, in writes of at most 16 KiB. It fails with OutputLimit, writing nothing, if b
// is longer than s.Left.
func (s *Sink) Write(b []byte) (int, error) {
	if s.Err == nil && uint64(len(b)) > s.Left {
		s.Err = OutputLimit
	}
	done := 0
	for s.Err == nil && done < len(b) {
		piece := b[done:min(done+maxWrite, len(b))]
		l := s.lend()
		n, err := s.Writer.Write(piece)
		s.giveBack(l)
		if err == nil && n < len(piece) {
			err = io.ErrShortWrite
		}
		done, s.Left, s.Err = done+n, s.Left-uint64(n), err
	}
	return done, s.Err
}

// Put puts v to s.Values.
func (s *Sink) Put(v View) error {
	if s.Err == nil && s.Values != nil {
		l := s.lend()
		s.Err = s.Values.Put(v)
		s.giveBack(l)
	}
	return s.Err
}

// lend lends the work of the call to Writer or Values.
func (s *Sink) lend() (l Loan) {
	if s.work != nil {
		l = s.work.Lend(s.work.Memory, s.work.Limits)
	}
	return l
}

// giveBack ends the loan l.
func (s *Sink) giveBack(l Loan) {
	if s.work != nil {
		s.work.Spent.Add(s.work.Return(l))
	}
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

// CallError is why a call failed. Code is "call_failed", "too_large", "busy", "refused",
// "cost_limit" or "memory_limit". Message says more of a call_failed. Err, if not nil, is the cause,
// which errors.Is and errors.As find: ErrTooLarge for a too_large, the error of the caller's sink or
// source for a call that is refused, and a *lazeprogram.RenderError for one that a template instance
// failed, which holds a Limit if it went past one.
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
