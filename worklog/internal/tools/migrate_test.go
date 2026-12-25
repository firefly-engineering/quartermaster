package tools

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// migrated is what the fixture's open items become, by record id: its kind, state, title and
// ref. 2026-10-16 holds, in note order, a Next line with no item, a Part's manual action, the
// open items of acme/web's buckets, one in acme/infra's, the carry-over rows still open and
// two lines of Process. The done and dropped items, the kept, dropped and done carry-over
// rows and the ticked boxes are not open.
var migrated = []struct{ id, kind, state, title, ref string }{
	{"call-the-vendor", "action", "TODO", "Call the vendor", ""},
	{"check-the-preview-deploy-by-hand", "action", "TODO", "Check the preview deploy by hand", ""},
	{"web-14", "decision", "TODO", "which session store?", "acme/web#14"},
	{"web-16", "decision", "TODO", "drop IE11?", "acme/web#16"},
	{"rotate-token", "action", "TODO", "Rotate the staging token", ""},
	{"web-12", "issue", "IN_REVIEW", "login stack, in review", "acme/web#12"},
	{"vendor-cred", "decision", "WAITING", "Vendor credential for the v3 runner, asked Tuesday", ""},
	{"bring-the-build-cache-online", "decision", "TODO", "Bring the build cache online", ""},
	{"write-the-onboarding-doc-draft", "decision", "TODO", "Write the onboarding doc | draft", ""},
	{"file-a-ticket-for-the-slow-ci-cache", "decision", "TODO", "File a ticket for the slow CI cache", ""},
	{"ask-about-the-cache-budget", "action", "TODO", "Ask about the cache budget", ""},
}

func migrateDeps(t *testing.T, files map[string]string, jj bool) Deps {
	t.Helper()
	files[shellCommandsData] = shellCommands
	return newDeps(t, monday, files, jj)
}

// TestMigrateFixture migrates a real-shaped note: the buckets, the carry-over, the markers and
// a prompt. The records are the open items, one commit writes them, a second run changes
// nothing, and the old note is not rewritten.
func TestMigrateFixture(t *testing.T) {
	t.Parallel()
	d := migrateDeps(t, map[string]string{fixtureDate + ".md": string(readFixture(t))}, true)
	out, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Source != fixtureDate || !out.Committed || !out.Changed || len(out.Existing) != 0 || len(out.Merged) != 0 || len(out.Warnings) != 0 {
		t.Fatalf("got %+v", out)
	}
	var got []string
	for _, c := range out.Created {
		got = append(got, strings.Join([]string{c.ID, c.Kind, c.State, c.Title, c.Ref}, "|"))
	}
	var want []string
	for _, w := range migrated {
		want = append(want, strings.Join([]string{w.id, w.kind, w.state, w.title, w.ref}, "|"))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Each record is a file, readable as a record.
	for _, w := range migrated {
		r, err := d.records().Get(w.id)
		if err != nil || string(r.Kind) != w.kind || r.State.String() != w.state || r.Created != fixtureDate {
			t.Errorf("%s: %+v, %v", w.id, r, err)
		}
	}

	// The map from old ids to new ones, for the items that had one.
	wantIDs := map[string]string{"session-store": "web-14", "login-stack": "web-12", "rotate-token": "rotate-token", "vendor-cred": "vendor-cred"}
	if len(out.IDs) != len(wantIDs) {
		t.Errorf("ids %v, want %v", out.IDs, wantIDs)
	}
	for old, id := range wantIDs {
		if out.IDs[old] != id {
			t.Errorf("ids[%s] = %q, want %q", old, out.IDs[old], id)
		}
	}

	// A decision with a prompt: its ref, route, cost, ▶ link and the prompt block under its new id.
	b, err := os.ReadFile(d.records().Path("web-14"))
	if err != nil {
		t.Fatal(err)
	}
	const web14 = "---\nstate: TODO\nkind: decision\ntitle: which session store?\nrepo: acme/web\nref: acme/web#14\nroute: /grill-with-docs\n" +
		"summary: \"\"\nrun: obsidian://shell-commands/?vault=worklog&execute=abc&_date=2026-10-19&_item=web-14\ncreated: 2026-10-16\nwas: session-store\n---\n" +
		"Migrated from [[2026-10-16#^session-store]].\n\nCost: 10 min.\n\n> [!prompt]- Prompt sent to web\n> ```qm-prompt id=web-14 to=web\n" +
		"> /grill-with-docs https://github.com/acme/web/issues/14\n> ```\n"
	if strings.ReplaceAll(string(b), "summary: \"\"\n", "") != strings.ReplaceAll(web14, "summary: \"\"\n", "") {
		t.Errorf("web-14:\n%s\nwant:\n%s", b, web14)
	}

	// Next's order is the rank of what it links: ^rotate-token, ^login-stack, then the line with no item.
	ranks := map[string]int{"rotate-token": 1, "web-12": 2, "call-the-vendor": 3}
	for id, rank := range ranks {
		if r, _ := d.records().Get(id); r == nil || r.Next != rank {
			t.Errorf("%s: next %+v, want %d", id, r, rank)
		}
	}
	if r, _ := d.records().Get("web-14"); r.Next != 0 {
		t.Errorf("web-14 is ranked %d", r.Next)
	}
	// The cost of a Next line and a carry-over row's verdict are kept in the body.
	if r, _ := d.records().Get("call-the-vendor"); !strings.Contains(r.Body, "Cost: 10 min.") {
		t.Errorf("call-the-vendor:\n%s", r.Body)
	}
	if r, _ := d.records().Get("bring-the-build-cache-online"); r.Repo != "acme/infra" || r.Summary != "offline" ||
		!strings.Contains(r.Body, "defer: hardware") {
		t.Errorf("the build cache: %+v", r)
	}
	if r, _ := d.records().Get("vendor-cred"); r.Repo != "acme/infra" {
		t.Errorf("vendor-cred: %+v", r)
	}

	// One commit, the old note untouched.
	log := d.head(t)
	if !strings.HasPrefix(log, "worklog(2026-10-19): migrate: migrate 2026-10-16: 11 records created, 0 existing") {
		t.Errorf("commit %q", log)
	}
	if d.note(t, fixtureDate) != string(readFixture(t)) {
		t.Error("the old note was rewritten")
	}

	// A second run changes nothing: every item is reported as existing.
	head, tree := len(d.commits(t)), vaultTree(t, d)
	again, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil {
		t.Fatal(err)
	}
	if again.Changed || again.Committed || len(again.Created) != 0 || len(again.Existing) != 11 || len(again.IDs) != 4 {
		t.Fatalf("second run %+v", again)
	}
	if len(d.commits(t)) != head || !maps.Equal(vaultTree(t, d), tree) {
		t.Errorf("the second run changed the vault:\n%s", d.log(t))
	}
}

// TestMigrateObsidianPadded reads the table-padded note as the other.
func TestMigrateObsidianPadded(t *testing.T) {
	t.Parallel()
	d := migrateDeps(t, map[string]string{fixtureDate + ".md": string(obsidianFixtureSrc)}, false)
	out, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range out.Created {
		ids = append(ids, c.ID)
	}
	var want []string
	for _, w := range migrated {
		want = append(want, w.id)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids %v, want %v", ids, want)
	}
}

// oldNoteSrc is a note of the old layout with one item of each kind of bucket, bosun's events,
// a ritual, a sent item and a dispatch marker.
const oldNoteSrc = "# Worklog — 2026-10-16\n\n**17:00 UTC:** done.\n\n## Rituals\n\n" +
	"- ⬜ weekly (scope): run it [▶ run](obsidian://x) — due ^ritual-weekly\n\n" +
	"## Bosun\n\n- ⬜ bosun holds its GitHub passes ^bosun-budget\n- ✅ cleared ^bosun-budget--2\n\n" +
	"## 🔄 acme/web\n\n### 🔄 What remains\n\n#### ⬜ Decisions for you\n\n" +
	"- ⬜ bosun could not triage [web#30](https://github.com/acme/web/issues/30) ^bosun-triage-acme-web\n\n" +
	"#### ⬜ Triage\n\n- ⬜ [web#31](https://github.com/acme/web/issues/31): needs a label ^triage-31\n\n" +
	"#### 🔄 Agent queue\n\n- 🔄 [web#40](https://github.com/acme/web/issues/40) batch · 30 min · Route: `/implement` · Tier: `complex-implementation` — PR up <!-- qm pane=p7 ws=/tmp/ws40 --> ^batch-40\n" +
	"- ⬜ a queue line with no ref ^queue-note\n\n" +
	"#### ⬜ Sent to other repos\n\n- ⬜ a grant → acme/infra, **sent**, [IaC#1](https://example.com/1) ^grant\n\n" +
	"#### ⏳ Waiting\n\n- ⏳ [web#41](https://github.com/acme/web/issues/41) waits on the vendor ^wait-41\n\n" +
	"## Process\n\n- —\n"

// TestMigrateKinds sets the kind of each record from where it was: bosun's ids and the Bosun
// section are events, ritual ids and Rituals are rituals, a bucket's kind else, and the buckets
// with none of their own give an issue with a ref and a decision without.
func TestMigrateKinds(t *testing.T) {
	t.Parallel()
	d := migrateDeps(t, map[string]string{fixtureDate + ".md": oldNoteSrc}, false)
	out, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range out.Created {
		got[c.ID] = c.Kind + " " + c.State
	}
	want := map[string]string{
		"ritual-weekly":         "ritual TODO",
		"bosun-budget":          "event TODO",
		"bosun-triage-acme-web": "event TODO",
		"triage-31":             "issue TODO", // a ref's record is named by it: web-31, below
		"web-31":                "triage TODO",
		"web-40":                "issue IN_PROGRESS",
		"queue-note":            "decision TODO",
		"grant":                 "send TODO",
		"web-41":                "issue WAITING",
	}
	delete(want, "triage-31")
	if !maps_equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	// An id with a `--n` suffix is a done event: not migrated. A slug of the old id otherwise.
	if _, ok := out.IDs["bosun-budget--2"]; ok {
		t.Error("a done event was migrated")
	}
	if out.IDs["bosun-budget"] != "bosun-budget" || out.IDs["triage-31"] != "web-31" || out.IDs["batch-40"] != "web-40" {
		t.Errorf("ids %v", out.IDs)
	}
	// The dispatch marker, tier, route, cost and summary are kept; the old id is `was`.
	r, err := d.records().Get("web-40")
	if err != nil {
		t.Fatal(err)
	}
	if r.Pane != "p7" || r.WS != "/tmp/ws40" || r.Tier != "complex-implementation" || r.Route != "/implement" || r.Summary != "PR up" ||
		r.Title != "batch" || !strings.Contains(r.Body, "Cost: 30 min.") {
		t.Errorf("web-40: %+v", r)
	}
	file, _ := os.ReadFile(d.records().Path("web-40"))
	if !strings.Contains(string(file), "\nwas: batch-40\n") {
		t.Errorf("web-40 lacks its old id:\n%s", file)
	}
	g, _ := d.records().Get("grant")
	if !strings.Contains(g.Body, "Sent to acme/infra, **sent**, [IaC#1](https://example.com/1).") || g.Repo != "acme/web" {
		t.Errorf("grant: %+v", g)
	}
	// A ritual's id is its record's: no `was`.
	if f, _ := os.ReadFile(d.records().Path("ritual-weekly")); strings.Contains(string(f), "was:") {
		t.Errorf("ritual-weekly:\n%s", f)
	}
}

func maps_equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestMigrateRefSeenTwice keeps the later item of a ref, with what the earlier held that the
// later lacks.
func TestMigrateRefSeenTwice(t *testing.T) {
	t.Parallel()
	const src = "# Worklog — 2026-10-16\n\n**17:00 UTC:** done.\n\n## 🔄 acme/web\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
		"- 🔄 [web#40](https://github.com/acme/web/issues/40) first · Route: `/implement` ^first\n\n" +
		"#### ⏳ Waiting\n\n- ⏳ [web#40](https://github.com/acme/web/issues/40) second ^second\n\n" +
		"## Next\n\n1. First · [[#^first|details]]\n\n"
	d := migrateDeps(t, map[string]string{fixtureDate + ".md": src}, false)
	out, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Created) != 1 || out.Created[0].ID != "web-40" || out.Created[0].State != "WAITING" || out.Created[0].Title != "second" ||
		len(out.Merged) != 1 || out.Merged[0].Old != "first" || out.Merged[0].Into != "^second" || out.Merged[0].Ref != "acme/web#40" {
		t.Fatalf("got %+v", out)
	}
	if r, _ := d.records().Get("web-40"); r.Route != "/implement" || r.Next != 1 {
		t.Errorf("the later item lost what the earlier held: %+v", r)
	}
}

// TestMigrateIDs makes ids unique and valid among items with none.
func TestMigrateIDs(t *testing.T) {
	t.Parallel()
	const src = "# Worklog — 2026-10-16\n\n**17:00 UTC:** done.\n\n## Process\n\n- Same line\n- Same line\n- ***\n"
	d := migrateDeps(t, map[string]string{fixtureDate + ".md": src}, false)
	out, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range out.Created {
		ids = append(ids, c.ID)
		if err := record.CheckID(c.ID); err != nil {
			t.Error(err)
		}
	}
	if want := []string{"same-line", "same-line-2", "item-9"}; !slices.Equal(ids, want) {
		t.Fatalf("ids %v, want %v", ids, want)
	}
}

// TestMigratePicksTheLatestOldNote skips a journal, or a future note, and --date names another.
func TestMigratePicksTheLatestOldNote(t *testing.T) {
	t.Parallel()
	const old = "# Worklog — 2026-10-15\n\n**17:00 UTC:** done.\n\n## Process\n\n- An older line\n"
	const journal = "# Worklog — 2026-10-17\n\n**08:00 UTC:** open.\n\n## Objectives\n\n| Objective | Done when | Progress |\n|---|---|---|\n| A (o/r) | a | ⬜ x |\n"
	d := migrateDeps(t, map[string]string{
		"2026-10-15.md": old, fixtureDate + ".md": string(readFixture(t)), "2026-10-17.md": journal, "2026-10-18.md": "\n",
		"2026-10-20.md": "# Worklog — 2026-10-20\n\n## Process\n\n- Tomorrow\n",
	}, false)
	out, err := d.migrate(t.Context(), MigrateInput{Date: "2026-10-15"})
	if err != nil || out.Source != "2026-10-15" || len(out.Created) != 1 || out.Created[0].ID != "an-older-line" {
		t.Fatalf("--date: %+v, %v", out, err)
	}
	out, err = d.migrate(t.Context(), MigrateInput{})
	if err != nil || out.Source != fixtureDate || len(out.Created) != 11 {
		t.Fatalf("latest: %+v, %v", out, err)
	}
}

func TestMigrateRefuses(t *testing.T) {
	t.Parallel()
	d := migrateDeps(t, map[string]string{"2026-10-16.md": "stray\n\n# Worklog — 2026-10-16\n", "2026-10-14.md": "# Worklog — 2026-10-14\n\n**08:00 UTC:** x.\n"}, false)
	for in, want := range map[string]string{
		"":           "2026-10-16.md does not parse",
		"2026-10-13": "no note for 2026-10-13",
		"../x":       "not a date",
	} {
		if _, err := d.migrate(t.Context(), MigrateInput{Date: in}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
	d = migrateDeps(t, map[string]string{"2026-10-14.md": "# Worklog — 2026-10-14\n\n**08:00 UTC:** x.\n"}, false)
	if _, err := d.migrate(t.Context(), MigrateInput{}); err == nil || !strings.Contains(err.Error(), "no note of the old layout") {
		t.Errorf("a vault with a journal only: %v", err)
	}
}

// TestMigrateCollision leaves the first record of a ref alone and files the second under its
// qualified id, as the store does for any creation.
func TestMigrateKeepsAnExistingRecord(t *testing.T) {
	t.Parallel()
	d := migrateDeps(t, map[string]string{fixtureDate + ".md": string(readFixture(t)),
		"items/web-14.md": "---\nstate: IN_PROGRESS\nkind: issue\nref: acme/web#14\ntitle: kept\n---\nmine\n"}, false)
	out, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Existing) != 1 || out.Existing[0].ID != "web-14" || out.Existing[0].State != "IN_PROGRESS" || len(out.Created) != 10 || out.IDs["session-store"] != "web-14" {
		t.Fatalf("got %+v", out)
	}
	if r, _ := d.records().Get("web-14"); r.Title != "kept" || r.Body != "mine\n" {
		t.Errorf("web-14 was rewritten: %+v", r)
	}
}

var _ = note.Todo

// vaultTree is every file of d's vault, by path, with its bytes.
func vaultTree(t *testing.T, d Deps) map[string]string {
	t.Helper()
	files := map[string]string{}
	vault := os.DirFS(filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir))
	err := fs.WalkDir(vault, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := fs.ReadFile(vault, p)
		files[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
