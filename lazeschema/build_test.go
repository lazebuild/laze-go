package lazeschema_test

import (
	"testing"

	"laze.build/laze/internal/lazetest"
	"laze.build/laze/lazeschema"
)

// TestBuildKeepsUses checks that a build does not write past the end of the slice passed as uses.
func TestBuildKeepsUses(t *testing.T) {
	doc := func(name string) lazeschema.Document {
		return lazetest.Must(lazeschema.Parse([]byte(`{"$schema":"laze:schema","$package":"` + name + `","x":"u8"}`)))
	}
	docs := []lazeschema.Document{doc("example:a"), doc("example:b")}
	if _, err := lazeschema.Build(doc("example:root"), docs[:1]...); err != nil {
		t.Fatal(err)
	}
	if got := docs[1].Package(); got != "example:b" {
		t.Errorf("the document past uses is now %s", got)
	}
}
