package wasmlib

import (
	"laze.build/laze"
	"laze.build/laze/internal/lib"
)

// Closure returns the packages of roots and those they import, once each by hash, each after those
// it imports.
func Closure(roots ...*laze.Linked) []*laze.Linked {
	type frame struct {
		l    *laze.Linked
		next int
	}
	var out []*laze.Linked
	held := map[string]bool{}
	for _, root := range roots {
		stack := []frame{{root, 0}}
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			switch {
			case held[top.l.Hash]:
				stack = stack[:len(stack)-1]
			case top.next < len(top.l.Imports):
				top.next++
				stack = append(stack, frame{top.l.Imports[top.next-1], 0})
			default:
				held[top.l.Hash] = true
				out = append(out, top.l)
			}
		}
	}
	return out
}

// Schemas writes the list that a call names its schemas with (laze spec/abi.md liblaze), of packages,
// each after those it imports, to a.
func Schemas(a *laze.Arena, packages []*laze.Linked) (lib.LinkedList, error) {
	list, err := lib.NewLinkedList(a, uint32(len(packages)))
	if err != nil {
		return list, err
	}
	places := map[string]uint32{}
	for i, l := range packages {
		x := list.At(uint32(i))
		file, err := a.NewBytes(l.Schema.Arena.Bytes())
		if err != nil {
			return list, err
		}
		x.SetFile(lib.Uint8List{L: file})
		imports, err := lib.NewUint32List(a, uint32(len(l.Imports)))
		if err != nil {
			return list, err
		}
		for k, m := range l.Imports {
			imports.Set(uint32(k), places[m.Hash])
		}
		x.SetImports(imports)
		places[l.Hash] = uint32(i)
	}
	return list, nil
}
