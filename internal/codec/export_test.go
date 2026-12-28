package codec

import (
	"laze.build/laze"
	"laze.build/laze/internal/offsets"
	meta "laze.build/laze/internal/schema"
)

// NodeData is a layout node as the codecs read it. Of Len, DiscSize and Fields, those that its kind does
// not have are 0.
type NodeData struct {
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

// ReadNode reads node i of l as the codecs do.
func ReadNode(l *laze.Linked, i uint32) NodeData {
	var t Models
	t.Reset(l)
	n := t.At(i)
	x := NodeData{
		Kind: uint8(n.Kind()), Height: n.Height(), Size: n.Size(), Align: n.Align(),
		Rest: n.Rest(), Fallback: n.Fallback(), Tag: string(n.Tag()),
		Shorthand: n.Shorthand(), Untagged: n.Untagged(), Entries: n.Entries(),
	}
	if n.l[offsets.NodeShape] != offsets.ShapeBase {
		switch n.Kind() {
		case meta.KindList:
			x.Len = n.Len()
		case meta.KindVariant, meta.KindResult:
			x.DiscSize = n.DiscSize()
		case meta.KindRecord, meta.KindTuple:
			x.Fields = n.FieldCount()
		}
	}
	if n.json() != nil {
		names := n.Names()
		for j := range names.Len() {
			x.Names = append(x.Names, string(names.At(j)))
		}
	}
	if x.Untagged {
		for c := range x.Classes {
			x.Classes[c] = n.class(Class(c))
		}
	}
	b, ok := n.Base64()
	x.Base64, x.HasBase64 = uint8(b), ok
	return x
}

// FindName returns the index of name k of node i of l, by the codecs' lookup.
func FindName(l *laze.Linked, i uint32, k []byte) (uint32, bool) {
	var t Models
	t.Reset(l)
	return t.At(i).Find(k)
}

// NameHash is the codecs' name hash.
func NameHash(k []byte, seed uint32) uint32 { return nameHash(k, seed) }
