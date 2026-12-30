package offsets

import "encoding/binary"

// Kind is the kind of a layout node.
type Kind uint8

const (
	KindBool Kind = iota
	KindS8
	KindU8
	KindS16
	KindU16
	KindS32
	KindU32
	KindS64
	KindU64
	KindF32
	KindF64
	KindChar
	KindString
	KindList
	KindRecord
	KindTuple
	KindVariant
	KindEnum
	KindOption
	KindResult
	KindMap
	KindFlags
	KindBox
	KindRule
	KindTrusted
	KindSink
	KindSource
	KindInterface
	KindWorld
)

var kindNames = [...]string{
	"bool", "s8", "u8", "s16", "u16", "s32", "u32", "s64", "u64", "f32", "f64", "char", "string",
	"list", "record", "tuple", "variant", "enum", "option", "result", "map", "flags", "box", "rule",
	"trusted", "sink", "source", "interface", "world",
}

// String returns k's name, as a schema's $type names it.
func (k Kind) String() string { return kindNames[k] }

// Signed reports whether k is a signed integer.
func (k Kind) Signed() bool { return k == KindS8 || k == KindS16 || k == KindS32 || k == KindS64 }

// Node is a layout node as bytes. Labels, Elem, Len, FieldCount, Checks, CaseCount and DiscSize each read
// a part that only some kinds have, which the caller knows the node to have.
type Node [SizeofNode]byte

func (n *Node) Kind() Kind     { return Kind(n[NodeKind]) }
func (n *Node) Plain() bool    { return n[NodePlain] != 0 }
func (n *Node) Height() uint32 { return uint32(n[NodeHeight]) }
func (n *Node) Size() uint32   { return le32(n[NodeSize:]) }
func (n *Node) Align() uint32  { return uint32(n[NodeAlign]) }

// IsRef reports whether n is an alias, a refinement or an import, which names another node.
func (n *Node) IsRef() bool { return n[NodeShape] == ShapeBase }

// Payload returns where the payload of a variant, option or result starts in it.
func (n *Node) Payload() uint32 { return n.Align() }

// Labels returns the number of cases of an enum, or of flags of a flags type.
func (n *Node) Labels() uint32 { return le32(n[NodeLabels:]) }

// Elem returns the element of a list or map, the payload of an option or box, or what a sink or a
// source takes.
func (n *Node) Elem() uint32 { return le32(n[NodeElem:]) }

// Len returns the length of a fixed list, or 0 for a list of any length.
func (n *Node) Len() uint32 { return le32(n[NodeLen:]) }

// FieldCount returns the number of fields of a record or tuple.
func (n *Node) FieldCount() uint32 { return le32(n[NodeFields+4:]) }

// Checks returns where the checks of a record or tuple start and end in the layout.
func (n *Node) Checks() (start, end uint32) {
	start = le32(n[NodeChecks:])
	return start, start + le32(n[NodeChecks+4:])*SizeofCheck
}

// CaseCount returns the number of cases of a variant or result.
func (n *Node) CaseCount() uint32 { return le32(n[NodeCases+4:]) }

// DiscSize returns the size of the discriminant of a variant or result.
func (n *Node) DiscSize() uint32 { return uint32(n[NodeDiscSize]) }

// Nodes are the nodes of a layout as bytes, taken once, so that a reader of many checks only a node's
// index.
type Nodes struct {
	Mem  []byte // the layout's arena
	List []byte // the nodes
}

// NodesOf returns the nodes of the layout at off of mem.
func NodesOf(mem []byte, off uint32) Nodes {
	types := mem[off+Types:]
	return Nodes{mem, mem[le32(types):][:le32(types[4:])*SizeofNode]}
}

// At returns node i.
func (s *Nodes) At(i uint32) *Node { return (*Node)(s.List[i*SizeofNode:]) }

// Field returns the offset and type of field i of record or tuple ty.
func (s *Nodes) Field(ty, i uint32) (uint32, uint32) {
	f := (*[SizeofField]byte)(s.Mem[le32(s.At(ty)[NodeFields:])+i*SizeofField:])
	return le32(f[FieldOffset:]), le32(f[FieldType:])
}

// Case returns the payload type of case i of variant or result ty, if it has one.
func (s *Nodes) Case(ty, i uint32) (uint32, bool) {
	c := (*[SizeofCase]byte)(s.Mem[le32(s.At(ty)[NodeCases:])+i*SizeofCase:])
	return le32(c[OptionPayload:]), c[0] != 0
}

func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
