// Package lazeguest is a wasm guest's side of the call ABI (laze spec/abi.md), for a guest written in
// Go and built for wasip1. On wasip1 it exports cabi_realloc, which Realloc serves.
//
// The code that templates/go-wasm generates for a world calls this package. Each export of the
// guest calls Export with a laze.Implementation of its interface. Each interface that the guest
// imports is an Import, a laze.Implementation over the wasm imports. World gives the host the guest's
// link info.
//
// The package also holds the views of laze:guest, whose interface info every guest exports: its
// value funcs names each func of the guest with its func hash, so a host checks them once, at
// instantiate. A host reads it with NewInfo.
//
// A call runs in the memory that the guest gives Start, and allocates no other.
//
// A call that needs more memory or steps than the guest has fails with too_large or cost_limit, and the guest takes
// the next call. An argument that just fits leaves no room for the work, so give Start several times the largest
// argument that the host lets through.
//
// A panic traps, and an instance that traps is broken: its host has to make a new one. A call traps on what
// breaks the ABI, and on any other error of an implementation. A domain error does not need a trap: it is part of
// the result type.
//
// A sink or a source that the host refuses is not an error of the guest: the export returns, and the host discards
// its result.
//
// The state of the ABI is global, as the guest's memory is. The guest holds at most MaxBuffers regions for
// the host at a time, and runs one call at a time.
package lazeguest
