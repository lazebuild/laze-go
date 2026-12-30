// Package laze reads and writes typed values in an arena, in place.
//
// An Arena holds values in the Canonical ABI layout, with pointers as offsets from its start. A
// View is a position in an arena. Generated views wrap one and read and write its bytes with
// constant offsets, sizes and strides. Every access is bounds-checked by Go, so corrupt or
// concurrently changed bytes panic rather than read outside the arena's values.
//
// An operation takes all of its memory from an arena, and so does the code that it calls. That makes the
// arena the bound of a request. Its block bounds the memory, and its steps bound the work, since a small rule
// or template can loop for a very long time in little memory.
package laze
