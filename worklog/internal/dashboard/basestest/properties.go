package basestest

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// nested is v with what a mapping or a list holds as the evaluator has it.
func nested(v any) any {
	switch v := v.(type) {
	case map[string]any:
		o := object{}
		for k, x := range v {
			o[k] = nested(x)
		}
		return o
	case []any:
		l := make(list, len(v))
		for i, x := range v {
			l[i] = nested(x)
		}
		return l
	case int:
		return float64(v)
	}
	return v
}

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
		out[key] = nested(v)
	}
	return out, nil
}
