// Package quartermaster embeds README.md for the test that loads its documented example, as package
// docs does for the spec's. No binary imports it.
package quartermaster

import _ "embed"

//go:embed README.md
var README []byte
