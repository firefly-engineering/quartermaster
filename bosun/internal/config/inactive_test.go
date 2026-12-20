package config

import (
	"slices"
	"testing"
)

func TestWithoutDropsOnlyDeclaredProjects(t *testing.T) {
	t.Parallel()
	c := Config{Projects: map[string]Project{"a/x": {}, "a/y": {}, "a/z": {}}}
	got, dropped := c.Without([]string{"a/y", "not/declared"})
	if !slices.Equal(dropped, []string{"a/y"}) {
		t.Errorf("dropped %v", dropped)
	}
	if _, ok := got.Projects["a/y"]; ok || len(got.Projects) != 2 {
		t.Errorf("projects %v", got.Projects)
	}
	if _, ok := got.Projects["not/declared"]; ok {
		t.Error("the checkbox added a project")
	}
	if len(c.Projects) != 3 {
		t.Errorf("the original lost projects: %v", c.Projects)
	}
}
