package tools

import (
	_ "embed"
	"slices"
	"testing"
)

// Embedded, not read from disk: a file the test opens by a relative path keys Go's test cache
// by its path in the checkout, so every fresh jj workspace would re-run this package. This
// applies to every fixture here, so the Obsidian reformat is embedded too.
//
//go:embed testdata/2026-10-16.md
var fixture []byte

//go:embed testdata/2026-10-16-obsidian.md
var obsidianFixtureSrc []byte

func readFixture(t *testing.T) []byte {
	t.Helper()
	return slices.Clone(fixture)
}
