// Package lazecbor decodes CBOR (RFC 8949) into laze values and encodes them back, as laze's CBOR
// encoding specifies. CBOR is a compact binary format with libraries in most languages. A string comes
// after its length and is copied whole, and a number is binary, so no digits are parsed.
//
// A Codec writes a value in one of two forms, which its Form field gives:
//
//   - Map, the default, writes a record as a map from field name to value, and a case by its name. It is
//     for a reader that may not have the schema, since any CBOR reader can make sense of it.
//   - Array writes a record as an array of its field values, and a case by its index. It is for a
//     reader that has the writer's schema. It has no names in it, so it is the smaller of the two, and
//     the faster to write and to read.
//
// A decoder takes both, and needs no option for it. A reader of the array form must have the writer's
// fields, cases and flags in the writer's order, and may have more after them, where each new field is
// an option. The bytes don't show a different order, so sides that may differ compare layout hashes.
//
// The codec reads each type's layout node in place, as package lazejson does, so a type needs nothing
// built ahead and a Codec holds only working memory. An *Error gives the offset and RFC 6901 pointer
// of the item at fault.
package lazecbor
