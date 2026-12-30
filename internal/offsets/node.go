package offsets

import "encoding/binary"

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
func (s *Nodes) At(i uint32) *[SizeofNode]byte { return (*[SizeofNode]byte)(s.List[i*SizeofNode:]) }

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
