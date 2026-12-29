package laze_test

import (
	"testing"

	"laze.build/laze"
	"laze.build/laze/internal/lazetest"
)

// An empty list or map is a valid argument, also of an arena that never held a value.
func TestEmptyListArgument(t *testing.T) {
	x, _ := lazetest.Must(lazetest.Build(`{"$schema":"laze:schema","$package":"example:case","l":{"$type":"list","of":"string"},"m":{"$type":"map","key":"string","value":"u32"},
		"i":{"$type":"interface","f":{"$type":"func","params":{"l":"l","m":"m"}}}}`, lazetest.NoDocuments)).Interface("i")
	arg := laze.Arg{Kind: laze.ArgList, List: lazetest.Must(new(laze.Arena).NewList(0, 8, 4))}
	if err := x.CheckArgs(0, []laze.Arg{arg, arg}, new(laze.Arena)); err != nil {
		t.Error(err)
	}
}
