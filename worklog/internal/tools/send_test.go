package tools

import (
	"bytes"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// recordSrc is a record's file: frontmatter fm, and a prompt block to to= with text when to is
// not empty.
func recordSrc(t *testing.T, id, fm, to, text string) string {
	t.Helper()
	r, err := record.Parse(id, []byte("---\n"+fm+"---\n"))
	if err != nil {
		t.Fatal(err)
	}
	if to != "" {
		if err := r.SetPrompt(to, text); err != nil {
			t.Fatal(err)
		}
	}
	b, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sessionStore is the fixture's record for a prompt: acme/web#14, whose prompt to= names the
// workspace web, and whose frontmatter may carry more (a tier).
func sessionStore(t *testing.T, more, to string) string {
	t.Helper()
	return recordSrc(t, "session-store", "state: TODO\nkind: issue\ntitle: which session store?\nrepo: acme/web\nref: acme/web#14\n"+more,
		to, "/grill-with-docs https://github.com/acme/web/issues/14")
}

// sendDeps are deps for a vault of records, with rex h, acme/web's checkout at /src/web, and the
// harnesses claude and glm (omp), glm for basic-implementation and claude for the rest.
func sendDeps(t *testing.T, recs map[string]string, h fakeRex) Deps {
	t.Helper()
	files := map[string]string{fixtureDate + ".md": journalSrc, shellCommandsData: shellCommands}
	for id, src := range recs {
		files["items/"+id+".md"] = src
	}
	d := newDeps(t, friday, files, true)
	d.Host.Rex = h.Client()
	d.Config.Projects.Repos = map[string]config.Project{"acme/web": {Path: "/src/web"}}
	d.Config.Harness = map[string]config.Harness{
		"claude": {Kind: "claude"},
		"glm":    {Kind: "omp", Args: []string{"--model", "glm-5"}},
	}
	routeTiers(&d.Config, map[string]string{config.DefaultTier: "claude", "basic-implementation": "glm"})
	return d
}

// rec reads record id back.
func (d Deps) rec(t *testing.T, id string) *record.Record {
	t.Helper()
	r, err := d.records().Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// mixed is a workspace of claude and omp agents in which only w1/p2 (omp) and w1/p6 (claude)
// are available: the rest are busy, in a fresh dispatch's checkout, or in a sibling directory.
func mixed() []rex.Agent {
	return []rex.Agent{
		rexAgent("claude", "", "working", "/src/web", 1),
		rexAgent("omp", "web-glm-glm", "idle", "/src/web", 2),
		rexAgent("claude", "web-14", "idle", "/ws/acme/web/issue-14", 3),
		rexAgent("claude", "", "idle", "/src/webapp", 4),
		rexAgent("claude", "", "blocked", "/src/web", 5),
		rexAgent("claude", "", "done", "/src/web/pkg", 6),
		rexAgent("claude", "", "idle", "/src/web", 7),
		rexAgent("claude", "", "", "/src/web", 8),
	}
}

// TestPromptSend sends a record's prompt, as a verb, to the first available agent of the
// harness its tier routes to in a mixed workspace, and records the agent's pane on it.
func TestPromptSend(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, tier, pane string
		command          string // the prompt's command, as the pane's harness runs it
		tabLabel         string // tab renamed after delivery, when the picked agent bears a spawn name
	}{
		{"no tier goes to default", "", "w1/p6", "/grill-with-docs", ""},
		{"a tier [tiers] lists", "basic-implementation", "w1/p2", "/skill:grill-with-docs", "tab-label w1/t2 session-store which session store?\n"},
		{"a tier [tiers] does not list", "design", "w1/p6", "/grill-with-docs", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			more := ""
			if c.tier != "" {
				more = "tier: " + c.tier + "\n"
			}
			h := newFakeRex(t, mixed()...)
			d := sendDeps(t, map[string]string{"session-store": sessionStore(t, more, "web")}, h)
			path := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, "items", "session-store.md")

			var out bytes.Buffer
			if err := RunVerb(t.Context(), All(d), "send", []byte(`{"item":"session-store"}`), &out); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`"item": "session-store"`, `"to": "web"`, `"pane": "` + c.pane + `"`,
				`"path": "` + path + `"`, `"changed": true`, `"committed": true`} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output lacks %s:\n%s", want, out.String())
				}
			}
			if want := prompt(c.pane, c.command+" https://github.com/acme/web/issues/14\n\n"+
				send.Closing(send.Item("session-store"), path, "", config.Flags{})) + c.tabLabel; h.Writes() != want {
				t.Errorf("rex got\n%s\nwant\n%s", h.Writes(), want)
			}
			if r := d.rec(t, "session-store"); r.Pane != c.pane || r.WS != "" || r.State != note.Todo {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// TestPromptSendKeepsFreshMarker leaves a fresh dispatch's marker as it is: its worker stays
// the record's agent, so refresh still closes its tab and removes its checkout (#146).
func TestPromptSendKeepsFreshMarker(t *testing.T) {
	t.Parallel()
	src := sessionStore(t, "pane: w1/p3\nws: /ws/acme/web/issue-14\n", "web")
	h := newFakeRex(t, mixed()...)
	d := sendDeps(t, map[string]string{"session-store": src}, h)
	out, err := d.promptSend(t.Context(), PromptSendInput{Item: "session-store"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Pane != "w1/p6" || out.Changed {
		t.Errorf("sent to %q, changed %v; want w1/p6 and nothing changed", out.Pane, out.Changed)
	}
	if calls := h.Writes(); !strings.Contains(calls, "paste w1/p6 /grill-with-docs") {
		t.Errorf("rex was not prompted:\n%s", calls)
	}
	if got := d.recordFile(t, "session-store"); got != src {
		t.Errorf("record changed:\n%s", got)
	}
}

// TestPromptSendSpawns starts an agent of the harness the record's tier routes to when none is
// available, in a new tab of the workspace at the checkout, without focus, then prompts it and
// records its pane. It is named the first free <repo>-<harness> among all live agents, in any
// workspace, and busy agents of the kind never prevent it.
func TestPromptSendSpawns(t *testing.T) {
	t.Parallel()
	busy := []rex.Agent{
		rexAgent("claude", "", "working", "/src/web", 1),
		rexAgent("claude", "", "blocked", "/src/web", 2),
		rexAgent("claude", "", "", "/src/web", 3),
		rexAgent("claude", "web-14", "idle", "/ws/acme/web/issue-14", 4),
		rexAgent("omp", "", "idle", "/src/web", 5),
	}
	elsewhere := rexAgent("claude", "web-claude-claude-2", "idle", "/src/other/web", 2)
	elsewhere.Workspace, elsewhere.Tab, elsewhere.Pane = "w2", "w2/t2", "w2/p2"
	for _, c := range []struct {
		name, tier string
		agents     []rex.Agent
		start      string // the command typed to start the agent
		agent      string // the name it starts
		command    string // the prompt's command, as the harness runs it
	}{
		{"no agent", "", nil, "claude", "web-claude-claude", "/grill-with-docs"},
		{"only busy agents", "", busy, "claude", "web-claude-claude", "/grill-with-docs"},
		{"only busy agents of a harness with args", "basic-implementation",
			[]rex.Agent{rexAgent("omp", "web-glm-glm", "working", "/src/web", 1), rexAgent("claude", "", "idle", "/src/web", 2)},
			"omp --model glm-5", "web-glm-glm-2", "/skill:grill-with-docs"},
		{"a name collision", "", []rex.Agent{rexAgent("claude", "web-claude-claude", "working", "/src/web", 1), elsewhere},
			"claude", "web-claude-claude-3", "/grill-with-docs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			more := ""
			if c.tier != "" {
				more = "tier: " + c.tier + "\n"
			}
			h := newFakeRex(t, c.agents...)
			d := sendDeps(t, map[string]string{"session-store": sessionStore(t, more, "web")}, h)
			path := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, "items", "session-store.md")
			out, err := d.promptSend(t.Context(), PromptSendInput{Item: "session-store"})
			if err != nil {
				t.Fatal(err)
			}
			if out.Pane != "w1/p9" || out.To != "web" || !out.Committed {
				t.Errorf("result %+v", out)
			}
			want := "window new w1 " + c.agent + " /src/web\n" + start("w1/p9", c.agent, c.start) +
				prompt("w1/p9", c.command+" https://github.com/acme/web/issues/14\n\n"+send.Closing(send.Item("session-store"), path, "", config.Flags{})) +
				"tab-label w1/t9 session-store which session store?\n"
			if got := h.Writes(); got != want {
				t.Errorf("rex got\n%s\nwant\n%s", got, want)
			}
			if r := d.rec(t, "session-store"); r.Pane != "w1/p9" {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// TestPromptSendRefuses checks prompt_send keeps send's validation, and prompts no agent and
// leaves the record as it was when it refuses.
func TestPromptSendRefuses(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		agents []rex.Agent
		fail   string // the rex call made to fail (rextest.State.Fail)
		in     PromptSendInput
		want   string
	}{
		{"no rex", nil, "", PromptSendInput{Item: "session-store"}, "rex not found"},
		{"a bad date", mixed(), "", PromptSendInput{Date: "today", Item: "session-store"}, "not a date"},
		{"a bad id", mixed(), "", PromptSendInput{Item: "../x"}, "not a record id"},
		{"no record", mixed(), "", PromptSendInput{Item: "nope"}, "no such record"},
		{"no prompt, finished", mixed(), "", PromptSendInput{Item: "bare"}, "no prompt block"},
		{"a spawn's tab not created", []rex.Agent{}, "window new", PromptSendInput{Item: "session-store"}, "window new failed"},
		{"a spawn's agent not started", []rex.Agent{}, "start", PromptSendInput{Item: "session-store"},
			"start failed; its tab, pane w1/p9, is closed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newFakeRex(t, c.agents...)
			src := sessionStore(t, "", "web")
			d := sendDeps(t, map[string]string{"session-store": src, "bare": recordSrc(t, "bare", "state: DONE\nkind: send\ntitle: bare\n", "", "")}, h)
			if c.agents == nil {
				d.Host.Rex = rex.Client{}
			}
			if c.fail != "" {
				h.fail(c.fail, "")
			}
			if _, err := d.promptSend(t.Context(), c.in); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want %q", err, c.want)
			}
			if calls := h.Writes(); strings.Contains(calls, "/grill-with-docs") {
				t.Errorf("rex was prompted:\n%s", calls)
			}
			if got := d.recordFile(t, "session-store"); got != src {
				t.Errorf("record changed:\n%s", got)
			}
		})
	}
}

// TestSendPromptNotTaken fails a send whose prompt failed, as one the agent did not take does
// (rex's tests cover that wait), and records no pane on the record, for prompt_send and a session
// dispatch alike; a dispatch that had claimed it puts it back.
func TestSendPromptNotTaken(t *testing.T) {
	t.Parallel()
	item := recordSrc(t, "web-20", "state: TODO\nkind: issue\ntitle: rename the store\nrepo: acme/web\nref: acme/web#20\ntier: basic-implementation\n", "", "")
	for name, send := range map[string]func(Deps) error{
		"prompt_send": func(d Deps) error {
			_, err := d.promptSend(t.Context(), PromptSendInput{Item: "session-store"})
			return err
		},
		"task_dispatch session": func(d Deps) error {
			_, err := d.taskDispatch(t.Context(), TaskDispatchInput{Ref: "acme/web#20"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			recs := map[string]string{"session-store": sessionStore(t, "", "web"), "web-20": item}
			h := newFakeRex(t, mixed()...)
			h.fail("prompt", "prompt not taken by w1/p2")
			d := sendDeps(t, recs, h)
			if err := send(d); err == nil || !strings.Contains(err.Error(), "prompt not taken by w1/p2") {
				t.Fatalf("%v, want the prompt not taken", err)
			}
			for id, src := range recs {
				if got := d.recordFile(t, id); got != src {
					t.Errorf("%s changed:\n%s", id, got)
				}
			}
		})
	}
}

// TestTaskDispatchSession dispatches a ref in session mode through the send path prompt_send
// takes: the harness of the record's tier, and its pane recorded with the claim.
func TestTaskDispatchSession(t *testing.T) {
	t.Parallel()
	item := recordSrc(t, "web-20", "state: TODO\nkind: issue\ntitle: rename the store\nrepo: acme/web\nref: acme/web#20\ntier: basic-implementation\n", "", "")
	h := newFakeRex(t, mixed()...)
	d := sendDeps(t, map[string]string{"web-20": item}, h)
	res, err := d.taskDispatch(t.Context(), TaskDispatchInput{Ref: "acme/web#20"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pane != "w1/p2" || res.Item != "web-20" || !res.Committed {
		t.Errorf("result %+v", res)
	}
	if r := d.rec(t, "web-20"); r.State != note.InProgress || r.Pane != "w1/p2" || r.WS != "" {
		t.Errorf("record %+v", r)
	}
	// Dispatched again while its worker runs, it is refused, naming its state.
	if _, err := d.taskDispatch(t.Context(), TaskDispatchInput{Ref: "acme/web#20"}); err == nil || !strings.Contains(err.Error(), "IN_PROGRESS") {
		t.Errorf("a claimed record was dispatched again: %v", err)
	}
}

// TestPromptSendToRepo resolves a block's to=owner/repo through the project's workspace
// (spec §9.2): one found is sent to as a label's is, and with none, an empty workspace is created
// labelled with the override or the repo's name, and the spawn opens the agent's tab as its first
// and only tab at the checkout, without focus.
func TestPromptSendToRepo(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		override string // the project's workspace override
		spaces   []rex.Workspace
		agents   []rex.Agent
		create   string // the label workspace create is given; "" for none
		to, pane string
	}{
		{name: "a workspace labelled with the repo's name", spaces: []rex.Workspace{{ID: "w1", Label: "web"}},
			agents: mixed(), to: "web", pane: "w1/p6"},
		{name: "none: created with the repo's name", create: "web", to: "web", pane: "w9/p10"},
		{name: "none: created with the override", override: "site", spaces: []rex.Workspace{{ID: "w1", Label: "web"}},
			create: "site", to: "site", pane: "w9/p10"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newFakeRex(t)
			h.workspaces(c.spaces...)
			d := sendDeps(t, map[string]string{"session-store": sessionStore(t, "", "acme/web")}, h)
			checkout := t.TempDir()
			agents := c.agents
			for i := range agents {
				agents[i].Cwd = strings.Replace(agents[i].Cwd, "/src/web", checkout, 1)
			}
			h.agents(agents...)
			d.Config.Projects.Repos["acme/web"] = config.Project{Path: checkout, Workspace: c.override}
			path := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, "items", "session-store.md")

			out, err := d.promptSend(t.Context(), PromptSendInput{Item: "session-store"})
			if err != nil {
				t.Fatal(err)
			}
			if out.To != c.to || out.Pane != c.pane || !out.Committed {
				t.Errorf("result %+v", out)
			}
			calls := h.Writes()
			want := prompt(c.pane, "/grill-with-docs https://github.com/acme/web/issues/14\n\n"+send.Closing(send.Item("session-store"), path, "", config.Flags{}))
			if c.create != "" {
				want = "session.create " + c.create + "\n" +
					"window new w9 web-claude-claude " + checkout + "\n" +
					start("w9/p10", "web-claude-claude", "claude") + want +
					"tab-label w9/t10 session-store which session store?\n"
			}
			if calls != want {
				t.Errorf("rex got\n%s\nwant\n%s", calls, want)
			}
			if r := d.rec(t, "session-store"); r.Pane != c.pane {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// TestPromptSendToRefuses checks what a block's to= never does: a bare label is looked up
// only, never created; to=owner/repo creates nothing without a checkout, clones nothing, and
// keeps panes of two workspaces in the checkout an error naming both.
func TestPromptSendToRefuses(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		to       bool // the block names acme/web, not the label web
		checkout bool // the checkout exists
		panes    []rex.Pane
		want     []string
	}{
		{name: "a bare label with no workspace", checkout: true, want: []string{`0 workspaces labelled "web"`}},
		{name: "owner/repo with no checkout", to: true, want: []string{"no checkout of it at", "nothing is cloned"}},
		{name: "owner/repo with panes of two workspaces in the checkout", to: true, checkout: true,
			panes: []rex.Pane{{ID: "w2/p1", Workspace: "w2", Tab: "w2/t1", Cwd: "CHECKOUT"}, {ID: "w3/p1", Workspace: "w3", Tab: "w3/t1", Cwd: "CHECKOUT/sub"}},
			want:  []string{`"api" (w2)`, `"docs" (w3)`, `projects."acme/web".workspace`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			to := "web"
			if c.to {
				to = "acme/web"
			}
			src := sessionStore(t, "", to)
			h := newFakeRex(t)
			h.workspaces(rex.Workspace{ID: "w2", Label: "api"}, rex.Workspace{ID: "w3", Label: "docs"})
			d := sendDeps(t, map[string]string{"session-store": src}, h)
			checkout := filepath.Join(t.TempDir(), "web")
			if c.checkout {
				checkout = t.TempDir()
			}
			for i := range c.panes {
				c.panes[i].Cwd = strings.Replace(c.panes[i].Cwd, "CHECKOUT", checkout, 1)
			}
			h.panes(c.panes...)
			d.Config.Projects.Repos["acme/web"] = config.Project{Path: checkout}

			_, err := d.promptSend(t.Context(), PromptSendInput{Item: "session-store"})
			for _, w := range c.want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("%v, want %q", err, w)
				}
			}
			if calls := h.Writes(); calls != "" {
				t.Errorf("rex created or prompted:\n%s", calls)
			}
			if got := d.recordFile(t, "session-store"); got != src {
				t.Errorf("record changed:\n%s", got)
			}
		})
	}
}

// routeTiers sets cfg's models and tier minimums so each tier in tiers, which maps it to a
// harness, resolves to that harness: one model per harness, named for it, with one channel.
func routeTiers(cfg *config.Config, tiers map[string]string) {
	cfg.Models, cfg.TierMinimum = nil, tiers
	for _, h := range slices.Sorted(maps.Values(tiers)) {
		if !slices.ContainsFunc(cfg.Models, func(m config.Model) bool { return m.Name == h }) {
			cfg.Models = append(cfg.Models, config.Model{Name: h, Channels: []config.Channel{{Harness: h}}})
		}
	}
}

// TestPromptSendReview checks prompt_send on an IN_REVIEW record with a PR: with Deps.Exe set
// it opens a rex tab running `<Exe> review ...`, and with Deps.Exe empty it refuses without
// opening a tab or touching the record.
func TestPromptSendReview(t *testing.T) {
	t.Parallel()
	const id = "review-me"
	src := recordSrc(t, id, "state: IN_REVIEW\nkind: issue\ntitle: review me\nrepo: acme/web\nref: acme/web#14\npr: https://github.com/acme/web/pull/15\n", "", "")

	t.Run("with Exe set", func(t *testing.T) {
		t.Parallel()
		h := newFakeRex(t)
		d := sendDeps(t, map[string]string{id: src}, h)
		d.Exe = "/bin/worklog"

		var out bytes.Buffer
		if err := RunVerb(t.Context(), All(d), "send", []byte(`{"item":"`+id+`"}`), &out); err != nil {
			t.Fatal(err)
		}
		if want := "window run w1 review " + id + " /src/web /bin/worklog review --date " + fixtureDate + " " + id + "\n"; h.Writes() != want {
			t.Errorf("rex got\n%s\nwant\n%s", h.Writes(), want)
		}
		for _, want := range []string{`"item": "` + id + `"`, `"to": "web"`, `"pane": "w1/p9"`, `"changed": false`, `"committed": false`} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("output lacks %s:\n%s", want, out.String())
			}
		}
		if got := d.recordFile(t, id); got != src {
			t.Errorf("record changed:\n%s", got)
		}
	})

	t.Run("with Flags set", func(t *testing.T) {
		t.Parallel()
		h := newFakeRex(t)
		d := sendDeps(t, map[string]string{id: src}, h)
		d.Exe = "/bin/worklog"
		d.Config.Flags = config.Flags{Config: "/etc/worklog.toml", Vault: "/repo"}

		var out bytes.Buffer
		if err := RunVerb(t.Context(), All(d), "send", []byte(`{"item":"`+id+`"}`), &out); err != nil {
			t.Fatal(err)
		}
		if want := "window run w1 review " + id + " /src/web /bin/worklog review --config /etc/worklog.toml --vault /repo --date " + fixtureDate + " " + id + "\n"; h.Writes() != want {
			t.Errorf("rex got\n%s\nwant\n%s", h.Writes(), want)
		}
	})

	t.Run("with Exe empty", func(t *testing.T) {
		t.Parallel()
		h := newFakeRex(t)
		d := sendDeps(t, map[string]string{id: src}, h)

		var out bytes.Buffer
		err := RunVerb(t.Context(), All(d), "send", []byte(`{"item":"`+id+`"}`), &out)
		const want = "review: cannot find this worklog executable to run in the tab"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		if calls := h.Writes(); calls != "" {
			t.Errorf("rex was called:\n%s", calls)
		}
		if got := d.recordFile(t, id); got != src {
			t.Errorf("record changed:\n%s", got)
		}
	})
}
