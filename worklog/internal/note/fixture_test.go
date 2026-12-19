package note

import "embed"

// Embedded, not read from disk: a file the test opens by a relative path keys Go's test cache
// by its path in the checkout, so every fresh jj workspace would re-run this package.
//
//go:embed testdata
var fixtures embed.FS

// sources is the package's own Go files, for TestNoRegexp; embedded for the same reason.
//
//go:embed *.go
var sources embed.FS
