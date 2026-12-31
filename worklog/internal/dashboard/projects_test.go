package dashboard

import (
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

func TestMergeProjectsCreatesTheFileWithEveryProjectActive(t *testing.T) {
	t.Parallel()
	out, added, err := MergeProjects(nil, []string{"acme/web", "acme/api", "acme/web"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(added, []string{"acme/api", "acme/web"}) {
		t.Errorf("added %v", added)
	}
	if !strings.HasPrefix(string(out), "---\nacme/api: true\nacme/web: true\n---\n") {
		t.Errorf("file:\n%s", out)
	}
	inactive, err := InactiveProjects(out)
	if err != nil || len(inactive) != 0 {
		t.Errorf("inactive %v, %v", inactive, err)
	}
}

func TestMergeProjectsNewFileBodyExplainsTextAndObsidian(t *testing.T) {
	t.Parallel()
	out, _, err := MergeProjects(nil, []string{"acme/api"})
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(out), "\n---\n")
	if !ok {
		t.Fatalf("no frontmatter fence:\n%s", out)
	}
	for _, want := range []string{"false", "Obsidian", "untick"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
}

// Regenerating adds what is missing and never flips a choice, or loses what the developer wrote.
func TestMergeProjectsKeepsTheDevelopersChoices(t *testing.T) {
	t.Parallel()
	cur := "---\n# off today\nacme/api: false\nacme/web: true\ntags:\n  - mine\n---\n# Mine\n\nnotes\n"
	out, added, err := MergeProjects([]byte(cur), []string{"acme/api", "acme/web", "acme/cli"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(added, []string{"acme/cli"}) {
		t.Errorf("added %v", added)
	}
	want := "---\n# off today\nacme/api: false\nacme/web: true\ntags:\n  - mine\nacme/cli: true\n---\n# Mine\n\nnotes\n"
	if string(out) != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	inactive, err := InactiveProjects(out)
	if err != nil || !slices.Equal(inactive, []string{"acme/api"}) {
		t.Errorf("inactive %v, %v", inactive, err)
	}
}

func TestMergeProjectsIsStableWhenNothingIsMissing(t *testing.T) {
	t.Parallel()
	cur := "---\nacme/api: false\n---\nbody\n"
	out, added, err := MergeProjects([]byte(cur), []string{"acme/api"})
	if err != nil || string(out) != cur || len(added) != 0 {
		t.Errorf("%q %v %v", out, added, err)
	}
}

func TestMergeProjectsGivesAFileWithNoFrontmatterOne(t *testing.T) {
	t.Parallel()
	out, _, err := MergeProjects([]byte("# my projects\n"), []string{"acme/api"})
	if err != nil || string(out) != "---\nacme/api: true\n---\n# my projects\n" {
		t.Errorf("%q %v", out, err)
	}
	out, _, err = MergeProjects([]byte("---\n---\nbody\n"), []string{"acme/api"})
	if err != nil || string(out) != "---\nacme/api: true\n---\nbody\n" {
		t.Errorf("empty frontmatter: %q %v", out, err)
	}
}

func TestProjectsRefuseFrontmatterThatIsNotAMapping(t *testing.T) {
	t.Parallel()
	bad := []byte("---\n- a\n---\n")
	if _, _, err := MergeProjects(bad, []string{"a/b"}); err == nil {
		t.Error("merged into a list")
	}
	if _, err := InactiveProjects(bad); err == nil {
		t.Error("read a list")
	}
	if _, err := InactiveProjects([]byte("---\na: [\n---\n")); err == nil {
		t.Error("read broken yaml")
	}
}

// Only a checkbox the developer unticked turns a project off: a missing key, a text or a
// ticked box leaves it on.
func TestInactiveProjectsAreTheUntickedBoxes(t *testing.T) {
	t.Parallel()
	cur := "---\nz/off: false\na/on: true\nb/text: \"false\"\nc/null:\nd/off: false\n---\n"
	got, err := InactiveProjects([]byte(cur))
	if err != nil || !slices.Equal(got, []string{"d/off", "z/off"}) {
		t.Errorf("inactive %v, %v", got, err)
	}
	if got, err := InactiveProjects(nil); err != nil || len(got) != 0 {
		t.Errorf("no file: %v, %v", got, err)
	}
}

// The base reads the same file and the same key the Go side writes.
func TestBaseFiltersEveryViewOnProjectsFile(t *testing.T) {
	t.Parallel()
	want := `file("` + ProjectsFile + `").properties[repo] != false`
	if got := inactiveFilter(); got != want {
		t.Errorf("filter %q, want %q", got, want)
	}
	// In the base's own filters, which every view inherits: no view can show an inactive project.
	var b struct{ Filters struct{ And []string } }
	if err := yaml.Unmarshal(Base(config.Defaults()), &b); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(b.Filters.And, want) {
		t.Errorf("no %s in the base's filters %v", want, b.Filters.And)
	}
}

// The profile is a property beside the projects': choosing changes it alone, and no profile, `false`
// included, is ever a project switched off.
func TestProfileProperty(t *testing.T) {
	t.Parallel()
	cur := "---\n# mine\nacme/api: false\nacme/web: true\n---\nnotes\n"
	if got, err := ChosenProfile([]byte(cur)); err != nil || got != "" {
		t.Errorf("none chosen: %q, %v", got, err)
	}
	for _, name := range []string{"work", "off", "none"} {
		out, err := SetProfile([]byte(cur), name)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := ChosenProfile(out); err != nil || got != name {
			t.Errorf("chose %q, %v; want %q", got, err, name)
		}
		if inactive, err := InactiveProjects(out); err != nil || !slices.Equal(inactive, []string{"acme/api"}) {
			t.Errorf("inactive %v, %v", inactive, err)
		}
		cur = string(out)
	}
	if cur != "---\n# mine\nacme/api: false\nacme/web: true\nprofile: none\n---\nnotes\n" {
		t.Errorf("file:\n%s", cur)
	}
	// As the developer types it, which YAML 1.1 has as a boolean.
	for text, want := range map[string]string{"off": "off", "false": "false", " work ": "work", "": ""} {
		src := []byte("---\nprofile: " + text + "\n---\n")
		if got, err := ChosenProfile(src); err != nil || got != want {
			t.Errorf("%q reads as %q, %v", text, got, err)
		}
		if inactive, err := InactiveProjects(src); err != nil || len(inactive) != 0 {
			t.Errorf("%q: inactive %v, %v", text, inactive, err)
		}
	}
	if _, err := ChosenProfile([]byte("---\nprofile: [a]\n---\n")); err == nil {
		t.Error("read a list")
	}
	if out, err := SetProfile(nil, "off"); err != nil || !strings.Contains(string(out), "# Projects") {
		t.Errorf("no file: %q, %v", out, err)
	}
}

// The view filter is a property of its own: choosing it leaves the profile and the projects alone, and
// the reverse, and it is never a project switched off.
func TestViewProperty(t *testing.T) {
	t.Parallel()
	cur, err := SetProfile([]byte("---\nacme/api: false\n---\nnotes\n"), "off")
	if err == nil {
		cur, err = SetView(cur, "work")
	}
	if err == nil {
		cur, err = SetProfile(cur, "home")
	}
	if err != nil || string(cur) != "---\nacme/api: false\nprofile: home\nview: work\n---\nnotes\n" {
		t.Errorf("%v, file:\n%s", err, cur)
	}
	if got, err := ChosenView(cur); err != nil || got != "work" {
		t.Errorf("reads as %q, %v", got, err)
	}
	src := []byte("---\nview: false\n---\n")
	if inactive, err := InactiveProjects(src); err != nil || len(inactive) != 0 {
		t.Errorf("inactive %v, %v", inactive, err)
	}
	if got, err := ChosenView(src); err != nil || got != "false" {
		t.Errorf("reads as %q, %v", got, err)
	}
	if got, err := ChosenView([]byte("---\nview: 'work '\n---\n")); err != nil || got != "work " {
		t.Errorf("not as Obsidian compares it: %q, %v", got, err)
	}
	if _, err := ChosenView([]byte("---\nview: [a]\n---\n")); err == nil || !strings.Contains(err.Error(), "view is not a text") {
		t.Errorf("read a list: %v", err)
	}
}
