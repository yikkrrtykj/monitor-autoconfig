package web

import (
	"io/fs"
	"testing"
)

// The package builds and answers without a frontend build; with one, the
// index is served from the embedded tree.
func TestDist(t *testing.T) {
	f := Dist()
	if f == nil {
		t.Log("no frontend build embedded (placeholder only)")
		return
	}
	if _, err := fs.ReadFile(f, "index.html"); err != nil {
		t.Fatal(err)
	}
}
