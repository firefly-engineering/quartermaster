package dashboard

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// ProjectsFile is the note that switches projects on and off (ADR 0022), at the vault's root.
// Its frontmatter holds one checkbox property per project, named by its `owner/repo`: ticked
// (`true`) is active, unticked (`false`) is inactive. Obsidian's properties editor toggles a
// checkbox property with a click; a list of text has no toggle, and a nested map is not
// editable there.
const ProjectsFile = "Projects.md"

// profileKey is the property of ProjectsFile that names the profile the developer chose, or
// vocab.ProfileNone or vocab.ProfileOff. No project is named so: a project has a `/`.
const profileKey = "profile"

// viewKey is the property of ProjectsFile that names the profile whose projects the dashboard's views
// show, or vocab.ProfileNone. It is no project's name either.
const viewKey = "view"

// projectsHint is the body of a Projects.md the worklog creates.
const projectsHint = "# Projects\n\nSet a project's property above to `false` (in Obsidian, untick it) to switch it off:\n" +
	"bosun skips it (no dispatch, no unblock, no merge) and the dashboard hides its records.\n" +
	"`bosun.toml` stays the allow-list: switching on a project bosun does not declare changes nothing.\n" +
	"A project new to the worklog is added as `true`.\n\n" +
	"A `" + profileKey + "` property says what bosun works on first: a profile of `worklog.toml`, `" + vocab.ProfileNone +
	"` (every project alike), or `" + vocab.ProfileOff + "` (it starts nothing new).\n" +
	"A `" + viewKey + "` property says whose records the dashboard shows, whatever bosun works on: a profile, or `" +
	vocab.ProfileNone + "` (every project).\n"

// inactiveFilter is the filter of the base: a record whose `repo` is an unticked project of
// ProjectsFile is out of every view. A repo the file does not name, and a record with no repo,
// stay in.
func inactiveFilter() string {
	return fmt.Sprintf("file(%q).properties[%s] != false", ProjectsFile, record.KeyRepo)
}

// inView is the formula of whether the view filter lets a record through, the Bases twin of
// viewmodel.View.Has. A name that is no profile of cfg hides nothing.
func inView(cfg config.Config) string {
	and := []string{"true"}
	for _, name := range slices.Sorted(maps.Keys(cfg.Profile)) {
		or := []string{fmt.Sprintf("file(%q).properties[%q] != %q", ProjectsFile, viewKey, name), record.KeyRepo + ".isEmpty()"}
		for _, p := range cfg.Profile[name].Projects {
			p = strings.ToLower(p) // GitHub's names have no case
			if owner, ok := strings.CutSuffix(p, "*"); ok {
				or = append(or, fmt.Sprintf("%s.lower().startsWith(%q)", record.KeyRepo, owner))
			} else {
				or = append(or, fmt.Sprintf("%s.lower() == %q", record.KeyRepo, p))
			}
		}
		and = append(and, "("+strings.Join(or, " || ")+")")
	}
	return strings.Join(and[min(1, len(and)-1):], " && ")
}

// splitFront cuts cur into its frontmatter (between the `---` fences) and the rest. ok is false
// when cur does not start with a fence line or has no closing one.
func splitFront(cur []byte) (front, rest []byte, ok bool) {
	after, found := bytes.CutPrefix(cur, []byte("---\n"))
	if !found {
		return nil, nil, false
	}
	if r, ok := bytes.CutPrefix(after, []byte("---\n")); ok { // empty frontmatter
		return nil, r, true
	}
	i := bytes.Index(after, []byte("\n---\n"))
	if i < 0 {
		if bytes.HasSuffix(after, []byte("\n---")) {
			return after[:len(after)-4], nil, true
		}
		return nil, nil, false
	}
	return after[:i+1], after[i+5:], true
}

// mapping parses front as a YAML mapping node; empty front is an empty mapping.
func mapping(front []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(front, &doc); err != nil {
		return nil, fmt.Errorf("%s: frontmatter: %w", ProjectsFile, err)
	}
	if doc.Kind == 0 {
		return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, nil
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: the frontmatter is not a mapping of properties", ProjectsFile)
	}
	return doc.Content[0], nil
}

// InactiveProjects is the projects cur switches off, sorted: the properties whose value is the
// boolean false. A missing property, a ticked one and any other value leave a project active.
// A missing file (cur empty) switches nothing off.
func InactiveProjects(cur []byte) ([]string, error) {
	front, _, ok := splitFront(cur)
	if !ok {
		return nil, nil
	}
	m, err := mapping(front)
	if err != nil {
		return nil, err
	}
	var out []string
	for i := 0; i+1 < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		if v.Tag == "!!bool" && v.Value == "false" && k.Value != profileKey && k.Value != viewKey {
			out = append(out, k.Value)
		}
	}
	slices.Sort(out)
	return out, nil
}

// ChosenProfile is the profile cur names, "" for none: whatever the property holds, as text, so that
// what is no profile can be told of.
func ChosenProfile(cur []byte) (string, error) {
	name, err := chosen(cur, profileKey)
	return strings.TrimSpace(name), err
}

// ChosenView is the view filter cur names, as ChosenProfile is the profile, but as it is
// written, spaces and all, since that is what the formula inView compares.
func ChosenView(cur []byte) (string, error) { return chosen(cur, viewKey) }

func chosen(cur []byte, key string) (string, error) {
	front, _, ok := splitFront(cur)
	if !ok {
		return "", nil
	}
	m, err := mapping(front)
	if err != nil {
		return "", err
	}
	switch v := lookup(m, key); {
	case empty(v):
		return "", nil
	case v.Kind != yaml.ScalarNode:
		return "", fmt.Errorf("%s: %s is not a text", ProjectsFile, key)
	default:
		return v.Value, nil
	}
}

// SetProfile is cur with name as the profile chosen, and nothing else of it changed; an empty cur gets
// the generated file.
func SetProfile(cur []byte, name string) ([]byte, error) { return choose(cur, profileKey, name) }

// SetView is cur with name as the view filter, as SetProfile is with the profile.
func SetView(cur []byte, name string) ([]byte, error) { return choose(cur, viewKey, name) }

func choose(cur []byte, key, name string) ([]byte, error) {
	cur, _, err := MergeProjects(cur, nil) // which gives it a frontmatter
	if err != nil {
		return nil, err
	}
	front, rest, _ := splitFront(cur)
	m, err := mapping(front)
	if err != nil {
		return nil, err
	}
	value := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}
	if old := lookup(m, key); old != nil {
		value.HeadComment, value.LineComment, value.FootComment = old.HeadComment, old.LineComment, old.FootComment
	}
	set(m, key, value)
	return joinFront(m, rest)
}

// MergeProjects is cur with a ticked property added for each of repos it lacks, and what it
// added, sorted. It never changes an existing property, whatever its value, nor the rest of
// the file. A file with no frontmatter gets one; an empty cur gets the whole generated file.
func MergeProjects(cur []byte, repos []string) (out []byte, added []string, err error) {
	front, rest, ok := splitFront(cur)
	if !ok {
		rest = cur
		if len(cur) == 0 {
			rest = []byte(projectsHint)
		}
	}
	m, err := mapping(front)
	if err != nil {
		return nil, nil, err
	}
	have := map[string]bool{}
	for i := 0; i < len(m.Content); i += 2 {
		have[m.Content[i].Value] = true
	}
	for _, r := range slices.Compact(slices.Sorted(slices.Values(repos))) {
		if r == "" || have[r] {
			continue
		}
		added = append(added, r)
		m.Content = append(m.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: r},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"})
	}
	if len(added) == 0 && ok {
		return cur, nil, nil
	}
	out, err = joinFront(m, rest)
	return out, added, err
}

// joinFront is the file whose frontmatter is m, with rest after it.
func joinFront(m *yaml.Node, rest []byte) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("---\n")
	if len(m.Content) > 0 {
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(m); err != nil {
			return nil, fmt.Errorf("encode %s: %w", ProjectsFile, err)
		}
		_ = enc.Close()
	}
	buf.WriteString("---\n")
	buf.Write(rest)
	return buf.Bytes(), nil
}
