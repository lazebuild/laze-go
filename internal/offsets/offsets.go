// Package offsets holds the offsets and sizes of laze:layout's records, and of laze:schema's schema
// record, for the readers that take them as bytes: laze's validator, copy and links, and the JSON
// codec. TestOffsets checks each against the generated views.
package offsets

// These are the offsets of a layout's fields.
const (
	Types      = 8
	Hashes     = 16
	Interfaces = 36
)

// These are the size of a node and the offsets of its fields. NodeShape is that of its shape's case.
const (
	SizeofNode = 40
	NodeKind   = 0
	NodePlain  = 1
	NodeHeight = 2
	NodeAlign  = 3
	NodeSize   = 4
	NodeShape  = 12
	NodeJSON   = 32
)

// These are the cases of a shape that a reader looks for. The kind of a data node gives its case
// (laze spec/layout.md Nodes).
const (
	ShapeElem = 2
	ShapeBase = 5
)

// These are the offsets in a node of the parts that its shape has. The cases share the bytes, so a
// part is read only from a node whose kind or shape has it.
const (
	NodeLabels   = 16 // labels: the number of cases or flags
	NodeElem     = 16 // elem: the type
	NodeLen      = 20
	NodeFields   = 16 // record
	NodeChecks   = 24
	NodeCases    = 16 // variant
	NodeDiscSize = 24
	NodeBase     = 16 // base: its case
	NodeTarget   = 20 // the node of an alias or refinement
	NodeFrom     = 20 // the schema of an import, and the type there
	NodeDecl     = 24
)

// BaseImport is the case of a base that is an import. The others, an alias and a refinement, both
// name a node of the same layout.
const BaseImport = 2

// These are the sizes of the records a node lists and the offsets of their fields. A case is an
// option, whose payload is at OptionPayload.
const (
	OptionPayload = 4
	SizeofField   = 8
	FieldOffset   = 0
	FieldType     = 4
	SizeofCheck   = 12
	CheckOffset   = 0
	CheckType     = 4
	CheckLevels   = 8
	CheckKind     = 9
	SizeofCase    = 8
)

// These are the offsets of an interface's node and members, and the size of a member and the
// offsets of its fields.
const (
	SizeofInterface  = 12
	InterfaceNode    = 0
	InterfaceMembers = 4
	SizeofMember     = 60
	MemberName       = 0
	MemberKind       = 8
	MemberParams     = 12
	MemberType       = 20
	MemberHash       = 28
	SizeofParam      = 12
	ParamName        = 0
	ParamType        = 8
)

// These are the offsets of a schema's package and declarations, the size of a declarations entry
// and the offset of its value, and the type variant's rule case.
const (
	SchemaPackage = 8
	SchemaDecls   = 28
	SizeofDecl    = 92
	DeclValue     = 8
	TypeCaseRule  = 23
)
