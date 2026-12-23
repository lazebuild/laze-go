package lazejson

import (
	"laze.build/laze"
	"laze.build/laze/internal/offsets"
	meta "laze.build/laze/internal/schema"
)

var (
	Escape       = escape
	IsSpace      = isSpace
	PlainRun     = plainRun
	StartsNumber = startsNumber
)

// CloseQuote returns the offset of the `"` closing the string whose body starts at i, or len(in).
func CloseQuote(in []byte, i uint32) uint32 {
	if q, ok := closeQuote(in, i); ok {
		return q
	}
	return uint32(len(in))
}

// PointerAt is the pointer of the value at offset in text.
func PointerAt(text []byte, offset uint32) string { return pointer(text[:min(int(offset), len(text))]) }

// Node is a layout node as the codec reads it. Of Len, DiscSize and Fields, those that its kind does
// not have are 0.
type Node struct {
	Kind                                    uint8
	Height, Size, Align                     uint32
	Len, DiscSize, Fields                   uint32
	Rest, Fallback                          uint32
	Names                                   []string
	Tag                                     string
	Classes                                 [6]uint32
	Shorthand, Untagged, Entries, HasBase64 bool
	Base64                                  uint8
}

// ReadNode reads node i of l as the codec does.
func ReadNode(l *laze.Linked, i uint32) Node {
	var t models
	t.reset(l)
	n := t.at(i)
	x := Node{
		Kind: uint8(n.kind()), Height: n.height(), Size: n.size(), Align: n.align(),
		Rest: n.rest(), Fallback: n.fallback(), Tag: string(n.tag()),
		Shorthand: n.shorthand(), Untagged: n.untagged(), Entries: n.entries(),
	}
	if n.l[offsets.NodeShape] != offsets.ShapeBase {
		switch n.kind() {
		case meta.KindList:
			x.Len = n.len()
		case meta.KindVariant, meta.KindResult:
			x.DiscSize = n.discSize()
		case meta.KindRecord, meta.KindTuple:
			x.Fields = n.fieldCount()
		}
	}
	for j := range n.nameCount() {
		x.Names = append(x.Names, string(n.name(j)))
	}
	if x.Untagged {
		for c := range x.Classes {
			x.Classes[c] = n.class(c)
		}
	}
	b, ok := n.base64()
	x.Base64, x.HasBase64 = uint8(b), ok
	return x
}

// FindName returns the index of name k of node i of l, by the codec's lookup.
func FindName(l *laze.Linked, i uint32, k []byte) (uint32, bool) {
	var t models
	t.reset(l)
	return t.at(i).find(k)
}

// NameHash is the codec's name hash.
func NameHash(k []byte, seed uint32) uint32 { return nameHash(k, seed) }
