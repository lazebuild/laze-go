// Package lazejson decodes JSON into laze values and encodes them back, as laze's JSON mapping
// specifies. It reads each type's layout node, with its JSON names and options, in place, so a type needs
// nothing built ahead.
//
// Unmarshal reads its text from an io.Reader and Marshal writes it to an io.Writer, a small piece at a time.
// Neither has all of it. All the memory that they take is in the laze.Arena that they are given, so its length
// bounds the memory of a request and of its response.
//
// The arena doesn't bound the length of a text, as spaces take no memory. For a sender that you don't trust, bound
// it with http.MaxBytesReader, whose error Unmarshal returns, or with io.LimitReader, which ends the text there:
//
//	order, err := lazejson.Unmarshal(a, shop.TypeOrder, http.MaxBytesReader(w, r.Body, 1<<20))
//
// An *Error gives the offset of the value at fault. Pointer turns it into an RFC 6901 pointer, such as
// /items/3/name, and LineCol into a line and column. Both need the text up to there, which an io.TeeReader keeps
// while Unmarshal reads it, as the example of Pointer shows. Find turns a pointer, such as a rule violation's path,
// into the offset of its value in the text.
package lazejson
