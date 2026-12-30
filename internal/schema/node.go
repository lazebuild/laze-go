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
