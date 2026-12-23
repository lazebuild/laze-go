package schema

import (
	"laze.build/laze"
	"laze.build/laze/internal/layout"
)

// NodeOf returns t's layout node. For a reference node, NodeOf(t.Deref()) is the data node it
// names.
func NodeOf(t laze.Type) layout.Node {
	return layout.Layout{VIEW: t.Linked.Layout}.Types().At(t.Index)
}

// ExprOf returns t's type expression: a declaration's value or an anonymous type's. A leaf, a
// primitive without $rules or an import stub, and a map's entry tuple have none, and ok is false.
func ExprOf(t laze.Type) (x Type, ok bool) {
	n := NodeOf(t)
	x = Type{VIEW: laze.View{Arena: t.Linked.Schema.Arena, Offset: n.Expr()}}
	if b, ok := n.Shape().Base(); ok {
		if b.CASE() == layout.NodeBaseCaseImport {
			return Type{}, false
		}
		return x, true
	}
	switch k := n.Kind(); {
	case k == layout.NodeKindTuple && x.CASE() == TypeCaseMap:
		return Type{}, false
	case k <= layout.NodeKindString && t.Index >= Schema{VIEW: t.Linked.Schema}.Declarations().Len():
		if _, rules := x.Rules(); !rules {
			return Type{}, false
		}
	}
	return x, true
}

// scalar returns a scalar expression's payload, which every scalar case holds at one place.
func (x Type) scalar() Scalar { s, _ := x.Bool(); return s }

// Rules returns the $rules of x, if present.
func (x Type) Rules() (RuleList, bool) {
	switch x.CASE() {
	case TypeCaseList:
		v, _ := x.List()
		return v.Rules().Get()
	case TypeCaseRecord:
		v, _ := x.Record()
		return v.Rules().Get()
	case TypeCaseTuple:
		v, _ := x.Tuple()
		return v.Rules().Get()
	case TypeCaseVariant:
		v, _ := x.Variant()
		return v.Rules().Get()
	case TypeCaseEnum:
		v, _ := x.Enum()
		return v.Rules().Get()
	case TypeCaseOption, TypeCaseBox:
		v, _ := x.Option()
		return v.Rules().Get()
	case TypeCaseResult:
		v, _ := x.Result()
		return v.Rules().Get()
	case TypeCaseMap:
		v, _ := x.Map()
		return v.Rules().Get()
	case TypeCaseFlags:
		v, _ := x.Flags()
		return v.Rules().Get()
	case TypeCaseRule:
		return RuleList{}, false
	case TypeCaseReference:
		v, _ := x.Reference()
		return v.Rules().Get()
	}
	return x.scalar().Rules().Get()
}

// JSONRest is the JSON name of a field that takes the members no other field's name takes.
const JSONRest = "..."

// FieldJSON returns the $json name of x, a view of x's schema.
func (x Type) FieldJSON() (name laze.String, hasName bool) {
	var n StringOption
	switch x.CASE() {
	case TypeCaseList:
		v, _ := x.List()
		j, ok := v.Json().Get()
		if !ok {
			return
		}
		n = j.Name()
	case TypeCaseVariant:
		v, _ := x.Variant()
		j, ok := v.Json().Get()
		if !ok {
			return
		}
		n = j.Name()
	case TypeCaseRule:
		return
	default:
		j, ok := x.fieldJSON().Get()
		if !ok {
			return
		}
		n = j.Name()
	}
	if s, ok := n.Get(); ok {
		name, hasName = s, true
	}
	return
}

func (x Type) fieldJSON() FieldJsonOption {
	switch x.CASE() {
	case TypeCaseRecord:
		v, _ := x.Record()
		return v.Json()
	case TypeCaseTuple:
		v, _ := x.Tuple()
		return v.Json()
	case TypeCaseEnum:
		v, _ := x.Enum()
		return v.Json()
	case TypeCaseOption, TypeCaseBox:
		v, _ := x.Option()
		return v.Json()
	case TypeCaseResult:
		v, _ := x.Result()
		return v.Json()
	case TypeCaseMap:
		v, _ := x.Map()
		return v.Json()
	case TypeCaseFlags:
		v, _ := x.Flags()
		return v.Json()
	case TypeCaseReference:
		v, _ := x.Reference()
		return v.Json()
	}
	return x.scalar().Json()
}
