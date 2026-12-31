package dashboard

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// The dashboard's files are generated, and the developer may edit them. What a newer binary
// generates reaches a vault part by part (spec §4.6): a part, such as one formula or one view, is
// untouched when it is what some worklog generated, and is then regenerated; any other content is
// the developer's, and is kept. What was generated is known by digest, from the manifest beside
// the snippet, and from legacy.json for the vaults written before there was one.

// ManifestFile holds, for each part of the dashboard, the digests of what was generated for it.
const ManifestFile = engine.DashboardManifest

// manifest is ManifestFile's content.
type manifest struct {
	// Parts is each part's generations, the last one last: those written, and those that
	// `worklog dashboard` kept an edit over.
	Parts map[string][]string `json:"parts"`
}

// legacyJSON is the parts that worklogs with no manifest generated, by digest. It is closed: a
// worklog that generates anything else writes the manifest.
//
//go:embed legacy.json
var legacyJSON []byte

var legacy = func() (m manifest) {
	if err := json.Unmarshal(legacyJSON, &m); err != nil {
		panic("dashboard: legacy.json: " + err.Error())
	}
	return m
}()

// Mode is how much Upkeep may change.
type Mode int

// The modes.
const (
	// Refresh regenerates the untouched parts of the files that exist. It leaves a part that a
	// later generation than this binary's wrote, so a server still running an old binary does not
	// undo a new one's work. A binary that goes back to an earlier text looks the same, and waits
	// for Write.
	Refresh Mode = iota
	// Write also creates the files that do not exist, and takes the edits it keeps as settled:
	// Refresh says no more of them until the generated part changes again.
	Write
	// Force replaces the files, edits and all.
	Force
)

// Files are the generated files of a vault that an upkeep reads and writes, nil for one that does
// not exist.
type Files struct {
	Base, Page, Snippet, Manifest []byte
}

// The parts' names, as the manifest and the warnings give them.
const (
	partLayout  = "layout, which is not a base's"
	partFilters = "filters"
	partPage    = "page"
	partSection = `section "` + viewmodel.SectionWaiting + `"`
	partSnippet = "snippet"
)

// developers stands in the manifest, where a digest does, for a part first seen as the developer's.
const developers = "developer's"

func partFormula(name string) string { return fmt.Sprintf("formula %q", name) }
func partView(name string) string    { return fmt.Sprintf("view %q", name) }

// upkeep is one run of Upkeep.
type upkeep struct {
	mode  Mode
	fresh bool // there was no manifest
	whole bool // the file at hand is written whole: it does not exist, or Force
	man   manifest

	// Of the file at hand: its parts the developer edited, those it lacks, and those a later
	// generation wrote.
	edited, lacks, newer []string
}

// Upkeep is cur, the vault's files, brought up to what this binary generates for cfg, and one
// warning for each file that is not: which edited parts it kept, and which parts it lacks.
func Upkeep(cur Files, cfg config.Config, mode Mode) (Files, []string, error) {
	u := &upkeep{mode: mode, fresh: cur.Manifest == nil}
	if !u.fresh {
		if err := json.Unmarshal(cur.Manifest, &u.man); err != nil && mode != Force {
			return cur, nil, fmt.Errorf("%s does not decode: remove it, or run `worklog dashboard --force`: %w", ManifestFile, err)
		}
	}
	if u.man.Parts == nil {
		u.man.Parts = map[string][]string{}
	}
	next := cur
	var warnings []string
	warn := func(file string) {
		if w := u.warning(file); w != "" {
			warnings = append(warnings, w)
		}
		u.edited, u.lacks, u.newer = nil, nil, nil
	}
	if u.whole = cur.Base == nil || mode == Force; cur.Base != nil || mode != Refresh {
		next.Base = u.base(cur.Base, cfg, embeds(cur.Page)) // before the page: it embeds only what the base has
		warn(BaseFile)
	}
	if u.whole = cur.Page == nil || mode == Force; cur.Page != nil || mode != Refresh {
		next.Page = u.page(cur.Page, next.Base)
		warn(PageFile)
	}
	if u.whole = cur.Snippet == nil || mode == Force; cur.Snippet != nil || mode != Refresh {
		if u.takes(partSnippet, digest(cur.Snippet), digest(Snippet()), cur.Snippet != nil, true) {
			next.Snippet = Snippet()
		}
		warn(SnippetFile)
	}
	if len(u.man.Parts) > 0 {
		b, err := json.MarshalIndent(u.man, "", "  ")
		if err != nil {
			return cur, nil, err
		}
		next.Manifest = append(b, '\n')
	}
	return next, warnings, nil
}

// takes decides whether the generated part, of digest gen, is written over the one of the file,
// of digest now, or added when the file has none. adds says whether a part that nothing is known
// to have generated is added. It keeps the manifest, and notes what is kept or lacking.
func (u *upkeep) takes(part, now, gen string, has, adds bool) bool {
	known := u.man.Parts[part]
	last := len(known) > 0 && known[len(known)-1] == gen
	record := func() {
		if !last {
			known = slices.DeleteFunc(slices.Clone(known), func(d string) bool { return d == gen })
			u.man.Parts[part] = append(known, gen)
		}
	}
	// A part that no worklog is known to have generated is the developer's as it stands, edited or
	// taken out: it is not one to add should it be missing later.
	theirs := func() {
		if len(known) == 0 {
			u.man.Parts[part] = []string{developers}
		}
	}
	// These formulas follow the config, which may go back to what it was.
	older := !last && slices.Contains(known, gen) && part != partFormula(modelFormula) && part != partFormula(inViewFormula)
	switch {
	case u.whole:
		record()
		return true
	case has && now == gen:
		if !older || u.mode != Refresh {
			record()
		}
		return false
	case has && !slices.Contains(known, now) && !slices.Contains(legacy.Parts[part], now):
		if !last {
			u.edited = append(u.edited, part)
		}
		theirs()
		if u.mode == Write {
			record()
		}
		return false
	case !has && (len(known) > 0 || !adds):
		u.lacks = append(u.lacks, part) // the developer took it out
		theirs()
		if u.mode == Write {
			record()
		}
		return false
	case older && u.mode == Refresh:
		u.newer = append(u.newer, part)
		return false
	}
	record()
	return true
}

// warning is what u noted of file, one line; "" for nothing.
func (u *upkeep) warning(file string) string {
	var says []string
	if len(u.edited) > 0 {
		s := "keeps the developer's " + strings.Join(u.edited, ", ") + ", which this worklog generates differently"
		if u.mode == Refresh {
			s += " (`worklog dashboard` keeps them and ends this warning)"
		}
		says = append(says, s)
	}
	if len(u.lacks) > 0 {
		says = append(says, "lacks "+strings.Join(u.lacks, ", "))
	}
	if len(u.newer) > 0 {
		says = append(says, "has "+strings.Join(u.newer, ", ")+
			" of a later generation than this worklog's: restart what runs an old binary, or, if this one is current "+
			"(it went back to an earlier text, or an old binary's `worklog dashboard` wrote last), run `worklog dashboard` to write its own")
		if len(says) == 1 {
			return file + " " + says[0]
		}
	}
	if len(says) == 0 {
		return ""
	}
	return file + " " + strings.Join(says, "; it ") + "; `worklog dashboard --force` replaces the whole file"
}

// base is the base cur with its untouched parts regenerated and the parts it never had added.
// embedded are the views the page shows: a view the developer took out of both is not missed, but
// one of a day is, as each day's note embeds it.
func (u *upkeep) base(cur []byte, cfg config.Config, embedded func(view string) bool) []byte {
	gen := Base(cfg)
	want := mustMapping(gen)
	doc, root := baseRoot(cur)
	var formulas, views *yaml.Node
	if root != nil {
		formulas, views = lookup(root, "formulas"), lookup(root, "views")
	}
	readable := root != nil && (empty(formulas) || formulas.Kind == yaml.MappingNode) && (empty(views) || views.Kind == yaml.SequenceNode)
	if !readable && !u.whole {
		if len(u.man.Parts[partLayout]) == 0 || u.mode == Write {
			u.edited = append(u.edited, partLayout)
		}
		if u.mode == Write {
			u.man.Parts[partLayout] = []string{developers}
		}
		return cur
	}
	delete(u.man.Parts, partLayout)
	if u.whole {
		doc, root, formulas, views = nil, &yaml.Node{Kind: yaml.MappingNode}, nil, nil
	}

	changed := false
	filters, settled := lookup(root, "filters"), len(u.man.Parts[partFilters]) > 0
	if f := lookup(want, "filters"); u.takes(partFilters, nodeDigest(filters), nodeDigest(f), filters != nil, false) {
		set(root, "filters", f)
		changed = true
	} else if settled {
		u.lacks = nil // a base may do without
	}
	// The first dashboard had icons and no actions; *Quick feedback* and *Design session* came with
	// the actions, so a base with no manifest that lacks them there never had them.
	first := u.fresh && !empty(formulas) && lookup(formulas, iconFormula) != nil && lookup(formulas, actionFormula) == nil
	wantFormulas := lookup(want, "formulas")
	for i := 0; i+1 < len(wantFormulas.Content); i += 2 {
		name, f := wantFormulas.Content[i].Value, wantFormulas.Content[i+1]
		var now *yaml.Node
		if !empty(formulas) {
			now = lookup(formulas, name)
		}
		if u.takes(partFormula(name), nodeDigest(now), nodeDigest(f), now != nil, true) {
			if empty(formulas) {
				formulas = &yaml.Node{Kind: yaml.MappingNode}
				set(root, "formulas", formulas)
			}
			formulas.Style &^= yaml.FlowStyle
			set(formulas, name, f)
			changed = true
		}
	}
	at := 0 // where a view that is missing goes: after the one generated before it
	for _, v := range lookup(want, "views").Content {
		name := viewName(v)
		i := -1
		if !empty(views) {
			i = slices.IndexFunc(views.Content, func(n *yaml.Node) bool { return viewName(n) == name })
		}
		var now *yaml.Node
		if i >= 0 {
			now = views.Content[i]
		}
		lacking := len(u.lacks)
		// A vault with no manifest may have lost any view but those that are newer than it.
		ofDay := slices.Contains(note.DaySections, name)
		adds := !u.fresh || name == viewmodel.SectionWaiting || ofDay || first && (name == viewmodel.SectionQuick || name == viewmodel.SectionDesign)
		if u.takes(partView(name), nodeDigest(now), nodeDigest(v), now != nil, adds) {
			if empty(views) {
				views = &yaml.Node{Kind: yaml.SequenceNode}
				set(root, "views", views)
			}
			views.Style &^= yaml.FlowStyle
			if i >= 0 {
				views.Content[i] = v
			} else {
				i = at
				views.Content = slices.Insert(views.Content, i, v)
			}
			changed = true
		} else if len(u.lacks) > lacking && !ofDay && !embedded(name) {
			u.lacks = u.lacks[:lacking]
		}
		if i >= 0 {
			at = i + 1
		}
	}
	// The first dashboard had its views in another order: one with nothing of the developer's takes
	// this one's.
	asGenerated := first && len(u.edited)+len(u.lacks) == 0 && len(root.Content) == len(want.Content) &&
		len(formulas.Content) == len(wantFormulas.Content) && len(views.Content) == len(lookup(want, "views").Content)
	switch {
	case !changed:
		return cur
	case doc == nil || asGenerated || nodeDigest(root) == nodeDigest(want):
		return gen
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return cur
	}
	_ = enc.Close()
	return buf.Bytes()
}

// page is the page cur regenerated around its pulse when it is untouched, else with the *Waiting
// on you* section when it never had it. A page never gains the embed of a view base lacks.
func (u *upkeep) page(cur, base []byte) []byte {
	has := embeds(cur)
	gen := PageKeeping(cur)
	shown := u.whole || !slices.ContainsFunc(viewmodel.PageSections, func(v string) bool { return !has(v) && !hasView(base, v) })
	written := shown && u.takes(partPage, pageDigest(cur), pageDigest(gen), cur != nil, true)
	const sectionDigest = "1" // it is there or not: its content is the embed
	switch known := len(u.man.Parts[partSection]) > 0; {
	case written || has(viewmodel.SectionWaiting):
		u.man.Parts[partSection] = []string{sectionDigest}
	case known: // the developer took it out
	default:
		added := cur
		if hasView(base, viewmodel.SectionWaiting) {
			added = AddToPage(cur)
		}
		done := !bytes.Equal(added, cur)
		if !done {
			u.lacks = append(u.lacks, partSection)
		}
		if done || u.mode == Write {
			u.man.Parts[partSection] = []string{sectionDigest}
		}
		return added
	}
	if !written {
		return cur
	}
	if cur == nil && u.mode != Force {
		for _, v := range viewmodel.PageSections {
			if !hasView(base, v) {
				gen = bytes.Replace(gen, []byte("\n"+Section(v)), nil, 1)
			}
		}
	}
	return gen
}

// embeds reports which views page shows; every view, for no page.
func embeds(page []byte) func(view string) bool {
	return func(view string) bool { return page == nil || bytes.Contains(page, []byte(embedOf(view))) }
}

// pageDigest is the digest of page without what bosun writes in its pulse.
func pageDigest(page []byte) string {
	if empty, ok := WithPulse(page, ""); ok {
		page = empty
	}
	return digest(page)
}

// digest names a content.
func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// nodeDigest is the digest of what n says: Obsidian writes a base its own way when any of it
// changes, which edits no other part. It is "" for a node that is absent or does not decode.
func nodeDigest(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	var v any
	if n.Decode(&v) != nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return digest(b)
}

// baseRoot is the document of src and the mapping it holds, nil for anything else.
func baseRoot(src []byte) (doc, root *yaml.Node) {
	doc = &yaml.Node{}
	if yaml.Unmarshal(src, doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil
	}
	return doc, doc.Content[0]
}

func mustMapping(src []byte) *yaml.Node {
	_, root := baseRoot(src)
	if root == nil {
		panic("dashboard: the generated base is no mapping")
	}
	return root
}

// empty reports whether n is absent or holds nothing.
func empty(n *yaml.Node) bool { return n == nil || n.Tag == "!!null" }

// lookup is the value of key in the mapping m, nil when it has none.
func lookup(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// set gives key the value v in the mapping m.
func set(m *yaml.Node, key string, v *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = v
			return
		}
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
}

func viewName(v *yaml.Node) string {
	if v.Kind != yaml.MappingNode {
		return ""
	}
	if n := lookup(v, "name"); n != nil {
		return n.Value
	}
	return ""
}

// hasView reports whether the base src has the view name.
func hasView(src []byte, name string) bool {
	_, root := baseRoot(src)
	if root == nil {
		return false
	}
	views := lookup(root, "views")
	return views != nil && slices.ContainsFunc(views.Content, func(v *yaml.Node) bool { return viewName(v) == name })
}

// Generated is every file as this binary generates it, around the pulse of cur's page.
func Generated(cur Files, cfg config.Config) Files {
	return Files{Base: Base(cfg), Page: PageKeeping(cur.Page), Snippet: Snippet(), Manifest: cur.Manifest}
}

// Same reports whether the file rel says the same as cur and as gen: a base however it is laid out.
func Same(rel string, cur, gen []byte) bool {
	if bytes.Equal(cur, gen) {
		return true
	}
	_, a := baseRoot(cur)
	return rel == BaseFile && a != nil && nodeDigest(a) == nodeDigest(mustMapping(gen))
}
