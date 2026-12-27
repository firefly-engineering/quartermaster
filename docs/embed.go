// Package docs embeds docs/rituals.md and docs/spec.md for the tests that load their examples: a
// test reading a file by a path in the checkout keys Go's test cache by that path, so every fresh
// jj workspace would re-run it (#344); //go:embed cannot reach a parent directory, so the package
// sits beside the files, as skills/embed.go does for the skill. No binary imports it, only the
// tests of worklog/internal/config and worklog/cmd/worklog, so the binaries and their nix sources
// stay clear of it.
package docs

import "embed"

//go:embed rituals.md
var Rituals embed.FS

//go:embed spec.md
var Spec []byte
