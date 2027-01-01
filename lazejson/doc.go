// Package lazejson decodes JSON into laze values and encodes them back, as laze's JSON mapping
// specifies. It reads each type's layout node, with its JSON names and options, in place, so a type needs
// nothing built ahead.
//
// Unmarshal decodes a value of a generated type, and Decode one of any type. They read the text from an io.Reader,
// and Marshal writes it to an io.Writer, a small piece at a time. None of them has all of it. A Decoder is
// an io.Writer that the text is written to, and an Encoder an io.Reader that it is read from, for a program that is
// handed the text in pieces, or that sends each piece itself.
// All the memory that they take is in the laze.Arena that they are given, so its length bounds the memory of a
// request and of its response.
//
// The arena doesn't bound the length of a text, as spaces take no memory. For a sender that you don't trust, bound
// it with http.MaxBytesReader, whose error Unmarshal returns, or with io.LimitReader, which ends the text there:
//
//	order, err := lazejson.Unmarshal[shop.Order](a, http.MaxBytesReader(w, r.Body, 1<<20))
//
// An *Error gives the offset of the value at fault. Pointer turns it into an RFC 6901 pointer, such as
// /items/3/name, and LineCol into a line and column. Both need the text up to there, which an io.TeeReader keeps
// while it is read, as the example of Pointer shows.
package lazejson
