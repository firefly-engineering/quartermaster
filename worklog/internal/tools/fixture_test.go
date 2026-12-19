package tools

import (
	_ "embed"
	"slices"
	"testing"
)

// Embedded, not read from disk: an opened file keys Go's test cache by path and mtime,
// so every fresh jj workspace would re-run this package.
//
//go:embed testdata/2026-10-16.md
var fixture []byte

func readFixture(t *testing.T) []byte {
	t.Helper()
	return slices.Clone(fixture)
}
