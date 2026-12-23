package tools

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestHelp walks every tool: its help names each property of the input schema the MCP server
// publishes for it, with that property's description.
func TestHelp(t *testing.T) {
	t.Parallel()
	all := All(Deps{})
	s := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	Register(s, all)
	listed, err := connect(t, s).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	type schema struct {
		Properties map[string]struct{ Description string }
	}
	inputs := map[string]schema{}
	for _, tl := range listed.Tools {
		var in schema
		if err := remarshal(tl.InputSchema, &in); err != nil {
			t.Fatal(err)
		}
		inputs[tl.Name] = in
	}
	list := HelpList(all)
	for _, tl := range all {
		name, verb := tl.Names()
		help, err := tl.Help()
		if err != nil {
			t.Fatalf("%s: %v", verb, err)
		}
		if !strings.Contains(list, "\n  "+verb+": ") {
			t.Errorf("the list lacks %s", verb)
		}
		for field, p := range inputs[name].Properties {
			if p.Description == "" {
				t.Errorf("%s: %s has no description", verb, field)
			}
			_, line, ok := strings.Cut(help, "\n  "+field+" (")
			line, _, _ = strings.Cut(line, "\n")
			if !ok || !strings.HasSuffix(line, "): "+p.Description) {
				t.Errorf("%s: help lacks %s and its description:\n%s", verb, field, help)
			}
		}
	}
}
