package tools

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// ErrUnknownField matches, with errors.Is, a Call refused for an input field the tool has not.
var ErrUnknownField = errors.New("unknown input field")

// unknownField marks a decode error as ErrUnknownField and adds no text to it.
type unknownField struct{}

func (unknownField) Error() string        { return "" }
func (unknownField) Is(target error) bool { return target == ErrUnknownField }

// Help implements Tool. The fields come from the same schema of In the MCP server publishes.
func (d Def[In, Out]) Help() (string, error) {
	s, err := jsonschema.For[In](nil)
	if err != nil {
		return "", fmt.Errorf("%s: %w", d.Name, err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "worklog note %s: %s\n\n", d.Verb, d.Description)
	if len(s.Properties) == 0 {
		b.WriteString("It takes no input fields.\n")
		return b.String(), nil
	}
	b.WriteString("Input fields, of one JSON object:\n")
	writeFields(&b, s, "  ")
	return b.String(), nil
}

// writeFields writes one line per property of the object schema s, in the struct's order, with
// the fields of an object, or of an array's objects, indented under it.
func writeFields(b *strings.Builder, s *jsonschema.Schema, indent string) {
	for _, name := range s.PropertyOrder {
		p := s.Properties[name]
		need := "optional"
		if slices.Contains(s.Required, name) {
			need = "required"
		}
		fmt.Fprintf(b, "%s%s (%s, %s): %s\n", indent, name, typeName(p), need, p.Description)
		if p.Items != nil {
			p = p.Items
		}
		writeFields(b, p, indent+"  ")
	}
}

// typeName is a schema's JSON type, without the null a pointer or slice also allows.
func typeName(s *jsonschema.Schema) string {
	name := s.Type
	for _, t := range s.Types {
		if t != "null" {
			name = t
		}
	}
	if name == "array" {
		return "array of " + typeName(s.Items)
	}
	return name
}

// HelpList is what `worklog note --help` prints: each verb and its description, one line each.
func HelpList(ts []Tool) string {
	var b strings.Builder
	b.WriteString("usage: worklog note [--config <file>] [--vault <repo>] <verb> [<json input>]\n" +
		"       worklog note <verb> --help\n\nVerbs:\n")
	for _, t := range ts {
		_, verb := t.Names()
		fmt.Fprintf(&b, "  %s: %s\n", verb, t.description())
	}
	return b.String()
}

// HelpVerb is the Help of the tool whose verb is verb, or ErrUnknownVerb.
func HelpVerb(ts []Tool, verb string) (string, error) {
	for _, t := range ts {
		if _, v := t.Names(); v == verb {
			return t.Help()
		}
	}
	return "", fmt.Errorf("%w %q", ErrUnknownVerb, verb)
}
