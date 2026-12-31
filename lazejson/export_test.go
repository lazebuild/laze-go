package lazejson

import "laze.build/laze"

var (
	IsSpace      = isSpace
	PlainRun     = plainRun
	StartsNumber = startsNumber
	StringEnd    = stringEnd
)

// FindName returns the index of name k of node i of l, by the codec's lookup.
func FindName(l *laze.Linked, i uint32, k []byte) (uint32, bool) {
	var t models
	t.reset(laze.Type{Linked: l})
	return t.at(i).find(k)
}

// NameHash is the codec's name hash.
func NameHash(k []byte, seed uint32) uint32 { return nameHash(k, seed) }
