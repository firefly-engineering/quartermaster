package dashboard

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// A vault's dashboard is the developer's once written, so a view added since reaches it by
// insertion alone: AddToPage adds *Waiting on you*, AddToBase it and the day's views, and neither
// changes a line of what is there. What they cannot place they leave as it is, for `--force`.

// embedOf is the page's embed of the view name.
func embedOf(name string) string { return fmt.Sprintf("![[%s#%s]]", BaseFile, name) }

// Section is a view's heading and embed, as the page and a day's note write them.
func Section(name string) string { return fmt.Sprintf("## %s\n\n%s\n", name, embedOf(name)) }

// AddToPage is the page cur with the *Waiting on you* section under the pulse block, or, in a
// page with no pulse, before the *Next* heading. A page that embeds the view, or has neither
// place, is returned as it is.
func AddToPage(cur []byte) []byte {
	s := string(cur)
	if strings.Contains(s, embedOf(ViewWaiting)) {
		return cur
	}
	if i := strings.Index(s, PulseEnd); i >= 0 {
		if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
			at := i + j + 1
			return []byte(s[:at] + "\n" + Section(ViewWaiting) + s[at:])
		}
		return []byte(s + "\n\n" + Section(ViewWaiting))
	}
	if i := strings.Index(s, "\n## "+ViewNext+"\n"); i >= 0 {
		return []byte(s[:i+1] + Section(ViewWaiting) + "\n" + s[i+1:])
	}
	return cur
}

// AddToBase is the base cur with those of *Waiting on you* and the day's views it lacks, by name,
// after its views and, of the formulas they show, those it lacks. A base that has them all, or
// whose views and formulas are not block YAML, is returned as it is.
func AddToBase(cur []byte, cfg config.Config) []byte {
	var doc yaml.Node
	if yaml.Unmarshal(cur, &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return cur
	}
	root := doc.Content[0]
	var views, formulas, afterViews *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		switch root.Content[i].Value {
		case "views":
			views = root.Content[i+1]
			if i+2 < len(root.Content) {
				afterViews = root.Content[i+2]
			}
		case "formulas":
			formulas = root.Content[i+1]
		}
	}
	if root.Style&yaml.FlowStyle != 0 || views == nil || !block(views, yaml.SequenceNode) ||
		formulas != nil && !block(formulas, yaml.MappingNode) {
		return cur
	}
	add := slices.DeleteFunc(append([]view{waitingView()}, dayViews()...), func(v view) bool { return hasView(views, v.Name) })
	if len(add) == 0 {
		return cur
	}

	lines := strings.SplitAfter(string(cur), "\n")
	if last := len(lines) - 1; lines[last] == "" {
		lines = lines[:last]
	} else {
		lines[last] += "\n"
	}
	// The view goes after the last one: before the key that follows `views`, else at the end.
	at := len(lines)
	if afterViews != nil {
		at = afterViews.Line - 1
	}
	first := lines[views.Content[0].Line-1]
	dash := len(first) - len(strings.TrimLeft(first, " "))
	added := indented(add, dash)

	all := build(cfg).Formulas
	missing := map[string]string{}
	for _, v := range add {
		for _, col := range v.Order {
			name, ok := strings.CutPrefix(col, formulaPrefix)
			if ok && (formulas == nil || lookup(formulas, name) == nil) {
				missing[name] = all[name]
			}
		}
	}
	// The line numbers are the ones read: the insertion further down is made first.
	formulasAt := -1
	if formulas != nil && len(missing) > 0 {
		key := formulas.Content[0]
		formulasAt = key.Line - 1
		if formulasAt >= at {
			lines = slices.Insert(lines, formulasAt, indented(missing, key.Column-1))
		}
	}
	lines = slices.Insert(lines, at, added)
	switch {
	case formulasAt >= 0 && formulasAt < at:
		lines = slices.Insert(lines, formulasAt, indented(missing, formulas.Content[0].Column-1))
	case formulas == nil:
		lines = append(lines, "formulas:\n"+indented(missing, 2))
	}

	out := []byte(strings.Join(lines, ""))
	if yaml.Unmarshal(out, new(yaml.Node)) != nil {
		return cur
	}
	return out
}

// block reports whether n is a non-empty collection of kind written one entry a line.
func block(n *yaml.Node, kind yaml.Kind) bool {
	return n.Kind == kind && n.Style&yaml.FlowStyle == 0 && len(n.Content) > 0
}

// HasWaitingView reports whether the base src has the *Waiting on you* view, which the page may
// only embed when it does.
func HasWaitingView(src []byte) bool {
	var doc yaml.Node
	if yaml.Unmarshal(src, &doc) != nil || len(doc.Content) != 1 {
		return false
	}
	views := lookup(doc.Content[0], "views")
	return views != nil && hasView(views, ViewWaiting)
}

// hasView reports whether views has a view called want.
func hasView(views *yaml.Node, want string) bool {
	return slices.ContainsFunc(views.Content, func(v *yaml.Node) bool {
		name := lookup(v, "name")
		return name != nil && name.Value == want
	})
}

// lookup is the value of key in the mapping m, nil when it has none.
func lookup(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// indented is v as YAML, each line behind indent spaces.
func indented(v any, indent int) string {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		panic("dashboard: " + err.Error()) // strings and views always encode
	}
	_ = enc.Close()
	pad := strings.Repeat(" ", indent)
	var b strings.Builder
	for _, l := range strings.SplitAfter(buf.String(), "\n") {
		if l != "" {
			b.WriteString(pad + l)
		}
	}
	return b.String()
}
