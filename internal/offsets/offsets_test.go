package offsets_test

import (
	"testing"

	"laze.build/laze/internal/layout"
	"laze.build/laze/internal/offsets"
)

func TestKinds(t *testing.T) {
	for k := range offsets.KindWorld + 1 {
		if got, want := k.String(), layout.NodeKind(k).String(); got != want {
			t.Errorf("kind %d is %s, want %s", k, got, want)
		}
	}
}
