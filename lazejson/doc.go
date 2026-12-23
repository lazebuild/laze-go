// Package lazejson decodes JSON into laze values and encodes them back, as laze's JSON mapping
// specifies. It reads each type's layout node, with its JSON names and options, in place, so a
// type needs nothing built ahead and a Codec holds only working memory. Decoding stages what it
// can't place yet on the arena's top, and encoding checks an unsorted map's keys in a work
// arena's free space. UnmarshalRead and MarshalWrite take an io.Reader and an io.Writer in place of
// text in memory.
//
// An *Error gives the offset and RFC 6901 pointer of the value at fault. LineCol turns an offset
// into a line and column, and Find turns a pointer, such as a rule violation's path, into the
// offset of its value in the JSON text. Encoder writes a value as JSON that is safe inside an HTML
// page's script, which lazeprogram uses for a template's JSON holes.
package lazejson
