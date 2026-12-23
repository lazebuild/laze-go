// Package lazeguest is a wasm guest's side of the call ABI (laze spec/abi.md), for a guest written in
// Go and built for wasip1. On wasip1 it exports cabi_realloc, which Realloc serves.
//
// The code that templates/go-wasm generates for a world calls this package. Each export of the
// guest calls Export with a laze.Implementation of its interface. Each interface that the guest
// imports is an Import, a laze.Implementation over the wasm imports, so a typed client calls
// it. World gives the host the guest's link info.
//
// The package also holds the views of laze:guest, whose interface info every guest exports: its
// value funcs names each func of the guest with its func hash, so a host checks them once, at
// instantiate. A host reads it with InfoClient.
//
// A panic traps, and the host drops a guest that traps. So a call traps on what breaks the ABI,
// on an implementation's error, and on a result that does not fit in its arena. A domain error
// does not need one: it is part of the result type. A sink or a source that the host refuses is not
// an error of the guest: the export returns, and the host discards its result.
//
// The state of the ABI is global, as the guest's memory is: at most MaxBuffers
// regions held for the host at a time. A guest runs one call at a time.
package lazeguest
