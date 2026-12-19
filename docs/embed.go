// Package docs embeds docs/rituals.md for the test that loads its examples: a test reading
// the file by a path in the checkout keys Go's test cache by that path, so every fresh jj
// workspace would re-run it (#344); //go:embed cannot reach a parent directory, so the
// package sits beside the file, as skills/embed.go does for the skill. No binary imports
// it, only worklog/internal/config's test, so the binaries and their nix sources stay clear
// of it.
package docs

import "embed"

//go:embed rituals.md
var Rituals embed.FS
