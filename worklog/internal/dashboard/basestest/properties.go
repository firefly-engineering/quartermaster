package basestest

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Properties are the properties of the note src as Obsidian has them: what its frontmatter says,
// with none of the worklog's reading of it.
func Properties(src string) (map[string]any, error) {
	front, opened := strings.CutPrefix(src, "---\n")
	front, _, closed := strings.Cut("\n"+front, "\n---\n")
	if !opened || !closed {
		return nil, errors.New("no frontmatter")
	}
	var nodes map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(front), &nodes); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for key, n := range nodes {
		var v any
		err := n.Decode(&v)
		switch n.Tag {
		case "!!timestamp":
			v = Date(n.Value)
		case "!!int", "!!float":
			v, err = strconv.ParseFloat(n.Value, 64)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		out[key] = v
	}
	return out, nil
}
