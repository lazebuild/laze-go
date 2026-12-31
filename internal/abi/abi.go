// Package abi has what the two sides of the call ABI of wasm guests (laze spec/abi.md), lazewasm and lazeguest,
// share: how values pass as core values and as bytes.
package abi

import (
	"laze.build/laze"
	"laze.build/laze/internal/arena"
	"laze.build/laze/internal/offsets"
)

const (
	// MaxLen bounds the bytes of a value that crosses, which are fewer.
	MaxLen = 1 << 28
	// MaxParams is the most core params of a func, with the address of a result's pair, and MaxMemory the most of its
	// params that are in memory.
	MaxParams = 17
	MaxMemory = 8
	// ErrorFd is the fd that a guest writes its own error to, for want of room or steps.
	ErrorFd = 1<<31 - 1
)

// Failed returns the error of a call that breaks the ABI, as message says.
func Failed(message string) error { return &laze.CallError{Code: "call_failed", Message: message} }

// Core returns the core value of a scalar of type t whose bits, as laze.Arg.Bits holds them, are bits.
// An i32 or an f32 is in the low 32 bits, and an integer narrower than that is extended to it (laze
// spec/abi.md Signature). A core value that crossed may have anything in the bits above, which this clears.
func Core(t laze.Type, bits uint64) uint64 {
	switch t.Kind() {
	case "s8":
		bits = uint64(int8(bits))
	case "u8":
		bits = uint64(uint8(bits))
	case "s16":
		bits = uint64(int16(bits))
	case "u16":
		bits = uint64(uint16(bits))
	case "s64", "u64", "f64":
		return bits
	}
	return uint64(uint32(bits))
}

// Raw reports whether a value of type t, in memory, crosses as its bytes: text or a list of u8. Any other crosses in
// an arena that has it at laze.Reserved (laze spec/abi.md Values). A list, a map or a box there is a pointer, which
// only says where the value is.
func Raw(t laze.Type) bool {
	switch t.Kind() {
	case "string", "trusted":
		return true
	case "list":
		return t.Pass() == laze.PassRange && t.Elem().Kind() == "u8"
	}
	return false
}

// Arg returns the value of type t in memory that crossed as b, in in, which it makes the arena of b. It checks no
// more than that b has the place of the value, and fails with a *laze.ValidateError if not.
func Arg(t laze.Type, b []byte, in *laze.Arena) (laze.Arg, error) {
	*in = laze.Arena(*arena.Open(b))
	if Raw(t) {
		return laze.Arg{Arena: in, Bits: uint64(len(b)) << 32}, nil
	}
	return Root(t, in)
}

// Root returns the value of type t that in, an arena that crossed, has at laze.Reserved. It checks no more than that
// in has the place of the value, and fails with a *laze.ValidateError if not.
func Root(t laze.Type, in *laze.Arena) (laze.Arg, error) {
	t = t.Deref()
	root := laze.View{Arena: in, Offset: laze.Reserved}
	switch n := (*offsets.Nodes)(t.Linked.Nodes()).At(t.Index); {
	case uint64(in.Len()) < laze.Reserved+uint64(n.Size()):
		return laze.Arg{}, &laze.ValidateError{Code: "out_of_bounds", Offset: laze.Reserved}
	case n.Kind() == offsets.KindBox && root.U32(0) == 0:
		return laze.Arg{}, &laze.ValidateError{Code: "null_box", Offset: laze.Reserved}
	}
	return t.At(root).Arg, nil
}

// Lower returns the bytes that x, a valid value of type t in memory, crosses as. If they are not x's own, they are an
// arena that holds a copy of x and nothing else, which Lower adds to a's values and pays for as a copy. It fails with
// laze.ErrTooLarge if a has no room, or if they are MaxLen or more, and with laze.ErrCostLimit if a has too few steps.
func Lower(t laze.Type, a *laze.Arena, x laze.Arg) ([]byte, error) {
	if Raw(t) {
		return x.List().Bytes(), nil
	}
	in := (*arena.Arena)(a)
	to := laze.Arena(arena.Make(in.Free(), in.Steps()))
	root, err := t.New(&to)
	if err != nil {
		return nil, err
	}
	err = t.CopyAt(root, x)
	in.SetSteps((*arena.Arena)(&to).Steps())
	if err != nil {
		return nil, err
	}
	b := to.Bytes()
	if len(b) >= MaxLen {
		return nil, laze.ErrTooLarge
	}
	in.SetLen(in.Len() + uint32(len(b)))
	return b, nil
}

// Lift adds the value of type t in memory that crossed as b to the values of a, and returns its bits, as the result of
// the call that runs in a. It checks the value in b, so that the call does not check it again. It fails with the error
// of the call.
func Lift(t laze.Type, a *laze.Arena, b []byte) (uint64, error) {
	var in laze.Arena
	x, err := Arg(t, b, &in)
	if err != nil {
		return 0, Failed("the result is not valid: " + err.Error())
	}
	(*arena.Arena)(a).Call().Checked = true
	return t.Result(a, x)
}
