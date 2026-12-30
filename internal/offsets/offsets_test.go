package offsets_test

import (
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/lazetest"
	"laze.build/laze/internal/offsets"
	meta "laze.build/laze/internal/schema"
)

func record(t *testing.T, l *laze.Linked, name string) laze.Type {
	t.Helper()
	ty, ok := l.Lookup(name)
	if !ok {
		t.Fatalf("no type %q", name)
	}
	return ty
}

func TestOffsets(t *testing.T) {
	node := func(name string) layout.Node { return meta.NodeOf(record(t, &layout.Compiled, name)) }
	field := func(name, field string) layout.NodeField {
		t.Helper()
		f, ok := lazetest.FieldOf(record(t, &layout.Compiled, name), field)
		if !ok {
			t.Fatalf("no field %s.%s", name, field)
		}
		return f
	}
	// A node's shape holds the parts of a kind at part, and those of a base at base.
	part := field("node", "shape").Offset() + uint32(node("nodeShape").Align())
	base := part + uint32(node("nodeBase").Align())
	for _, c := range []struct {
		record, field string
		from, offset  uint32
	}{
		{"layout", "types", 0, offsets.Types}, {"layout", "hashes", 0, offsets.Hashes},
		{"layout", "interfaces", 0, offsets.Interfaces},
		{"node", "kind", 0, offsets.NodeKind}, {"node", "plain", 0, offsets.NodePlain},
		{"node", "height", 0, offsets.NodeHeight}, {"node", "align", 0, offsets.NodeAlign},
		{"node", "size", 0, offsets.NodeSize}, {"node", "shape", 0, offsets.NodeShape}, {"node", "json", 0, offsets.NodeJSON},
		{"nodeElem", "type", part, offsets.NodeElem}, {"nodeElem", "len", part, offsets.NodeLen},
		{"nodeRecord", "fields", part, offsets.NodeFields}, {"nodeRecord", "checks", part, offsets.NodeChecks},
		{"nodeVariant", "cases", part, offsets.NodeCases}, {"nodeVariant", "discSize", part, offsets.NodeDiscSize},
		{"nodeImport", "from", base, offsets.NodeFrom}, {"nodeImport", "decl", base, offsets.NodeDecl},
		{"nodeField", "offset", 0, offsets.FieldOffset}, {"nodeField", "type", 0, offsets.FieldType},
		{"nodeCheck", "offset", 0, offsets.CheckOffset}, {"nodeCheck", "type", 0, offsets.CheckType},
		{"nodeCheck", "levels", 0, offsets.CheckLevels}, {"nodeCheck", "kind", 0, offsets.CheckKind},
		{"interfaceDecl", "node", 0, offsets.InterfaceNode}, {"interfaceDecl", "members", 0, offsets.InterfaceMembers},
		{"member", "name", 0, offsets.MemberName}, {"member", "kind", 0, offsets.MemberKind},
		{"member", "params", 0, offsets.MemberParams}, {"member", "type", 0, offsets.MemberType},
		{"member", "hash", 0, offsets.MemberHash},
		{"memberParam", "name", 0, offsets.ParamName}, {"memberParam", "type", 0, offsets.ParamType},
	} {
		if got := c.from + field(c.record, c.field).Offset(); got != c.offset {
			t.Errorf("%s.%s at %d, want %d", c.record, c.field, c.offset, got)
		}
	}
	if got, want := [3]uint32{offsets.NodeLabels, offsets.NodeBase, offsets.NodeTarget}, [3]uint32{part, part, base}; got != want {
		t.Errorf("labels, base and target at %v, want %v", got, want)
	}
	if got, want := [3]int{offsets.ShapeElem, offsets.ShapeBase, offsets.BaseImport},
		[3]int{int(layout.NodeShapeCaseElem), int(layout.NodeShapeCaseBase), int(layout.NodeBaseCaseImport)}; got != want {
		t.Errorf("cases elem, base and import are %v, want %v", got, want)
	}
	for name, size := range map[string]uint32{
		"node": offsets.SizeofNode, "nodeField": offsets.SizeofField, "nodeCheck": offsets.SizeofCheck,
		"interfaceDecl": offsets.SizeofInterface, "member": offsets.SizeofMember, "memberParam": offsets.SizeofParam,
	} {
		if got := node(name).Size(); got != size {
			t.Errorf("%s: size %d, want %d", name, size, got)
		}
	}
	cases := laze.Type{Linked: &layout.Compiled, Index: field("nodeVariant", "cases").Type()}
	option := meta.NodeOf(cases.Elem())
	if got, want := [2]uint32{offsets.SizeofCase, offsets.OptionPayload}, [2]uint32{option.Size(), uint32(option.Align())}; got != want {
		t.Errorf("size and payload of a case %v, want %v", got, want)
	}
	pkg, _ := lazetest.FieldOf(meta.TypeSchema, "package")
	decls, _ := lazetest.FieldOf(meta.TypeSchema, "declarations")
	entry := meta.NodeOf(record(t, &meta.Compiled, "declarations").Elem())
	parts, _ := entry.Shape().Record()
	if got, want := [4]uint32{pkg.Offset(), decls.Offset(), entry.Size(), parts.Fields().At(1).Offset()},
		[4]uint32{offsets.SchemaPackage, offsets.SchemaDecls, offsets.SizeofDecl, offsets.DeclValue}; got != want {
		t.Errorf("schema offsets %v, want %v", want, got)
	}
	if got := uint32(meta.TypeCaseRule); got != offsets.TypeCaseRule {
		t.Errorf("rule case %d, want %d", offsets.TypeCaseRule, got)
	}
}

func TestKinds(t *testing.T) {
	for k := range offsets.KindWorld + 1 {
		if got, want := k.String(), layout.NodeKind(k).String(); got != want {
			t.Errorf("kind %d is %s, want %s", k, got, want)
		}
	}
}
