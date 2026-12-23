package lazetest

import (
	"errors"

	"laze.build/laze"
	"laze.build/laze/lazeschema"
)

// Build builds the document root as a host does: it loads, through load, the document of each name
// that a document uses and none it has holds. One that load has none of, or that does not decode, is
// left out, so the build fails load at its entry.
func Build(root string, load func(name string) ([]byte, error)) (*laze.Linked, error) {
	d, err := lazeschema.Parse([]byte(root))
	if err != nil {
		return nil, err
	}
	docs := []lazeschema.Document{d}
	held := map[string]bool{d.Package(): true}
	for i := 0; i < len(docs); i++ {
		for _, name := range docs[i].Uses() {
			if held[name] {
				continue
			}
			held[name] = true
			text, err := load(name)
			if err != nil {
				continue
			}
			if d, err := lazeschema.Parse(text); err == nil {
				held[d.Package()] = true
				docs = append(docs, d)
			}
		}
	}
	return lazeschema.Build(docs[0], docs[1:]...)
}

// NoDocuments is a load of Build that has none.
func NoDocuments(name string) ([]byte, error) { return nil, errors.New("no document of " + name) }
