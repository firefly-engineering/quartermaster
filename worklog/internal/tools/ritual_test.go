package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
)

const secret = "ya29.A0-SECRET-TOKEN"

// ritualDeps is the fixture's deps with two rituals and a runner standing in for their checks:
// gcloud's exits 1, printing a token to stdout, and claude's passes, printing one too.
func ritualDeps(t *testing.T, claudeFails *bool) Deps {
	t.Helper()
	d := vaultDeps(t, nil)
	routeTiers(&d.Config, map[string]string{config.DefaultTier: "claude", "design": "omp"})
	d.Config.Harness = map[string]config.Harness{"claude": {Kind: "claude"}, "omp": {Kind: "omp", Account: "glm"}}
	d.Config.Rituals = []config.Ritual{
		{Name: "gcloud", Scope: "project:acme/infra", Check: []string{"gcloud", "token"},
			Action: config.RitualAction{Argv: []string{"gcloud", "auth", "login"}}, Timeout: config.Duration(time.Second)},
		{Name: "claude", Scope: "harness:claude", Check: []string{"claude", "status"},
			Action: config.RitualAction{Text: "Log in with the browser."}, Timeout: config.Duration(time.Second)},
	}
	d.Ritual = func(_ context.Context, argv []string) error {
		if argv[0] == "claude" && !*claudeFails {
			return nil
		}
		return &command.ExitError{Args: argv, Stdout: []byte(secret), Stderr: []byte("ERROR: reauth\nmore")}
	}
	return d
}

func TestRituals(t *testing.T) {
	t.Parallel()
	fails := true
	d := ritualDeps(t, &fails)
	out, err := d.rituals(t.Context(), RitualsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Changed || !out.Committed || len(out.Rituals) != 2 ||
		out.Rituals[0].Name != "gcloud" || !out.Rituals[0].Due || out.Rituals[0].Scope != "project:acme/infra" || out.Rituals[0].Why != "check failed: ERROR: reauth" ||
		!out.Rituals[1].Due {
		t.Fatalf("out %+v", out)
	}
	if len(out.Tiers) != 2 || out.Tiers["default"] != "claude" || out.Tiers["design"] != "omp" {
		t.Errorf("tiers %v, want each tier's harness", out.Tiers)
	}
	if out.TierMinimum["design"] != "omp" || out.TierMinimum["default"] != "claude" {
		t.Errorf("tier_minimum %v", out.TierMinimum)
	}
	if len(out.Models) != 2 || out.Models[1].Name != "omp" ||
		out.Models[1].Channels[0] != (ChannelView{Harness: "omp", Quota: QuotaView{Account: "glm"}}) {
		t.Errorf("models %+v, want each with its channels' harness and quota", out.Models)
	}
	if h := out.Harnesses["claude"]; h.Kind != "claude" || h.Account != "claude" || out.Harnesses["omp"].Account != "glm" {
		t.Errorf("harnesses %v, want each harness's account", out.Harnesses)
	}
	gcloud, claude := d.recordFile(t, "ritual-gcloud"), d.recordFile(t, "ritual-claude")
	for _, want := range []string{"kind: ritual", "state: TODO", "summary: 'check failed: ERROR: reauth'",
		"gcloud (project:acme/infra): `gcloud auth login`", "run: obsidian://shell-commands/?vault=", "&_item=ritual-gcloud"} {
		if !strings.Contains(gcloud, want) {
			t.Errorf("gcloud's record lacks %q:\n%s", want, gcloud)
		}
	}
	if !strings.Contains(claude, "claude (harness:claude): Log in with the browser.") || strings.Contains(claude, "run:") {
		t.Errorf("claude's record:\n%s", claude)
	}
	if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log,
		"worklog(2026-10-16): rituals: ritual-gcloud due, ritual-claude due\n") {
		t.Errorf("commit %q", log)
	}

	// Stdout never reaches the note, the output or the commit message.
	fails = false
	out2, err := d.rituals(t.Context(), RitualsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out2.Rituals[1].Due || !out2.Rituals[0].Due {
		t.Fatalf("out %+v", out2)
	}
	b, err := ritualsTool(d).Call(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for what, text := range map[string]string{
		"record": d.recordFile(t, "ritual-gcloud") + d.recordFile(t, "ritual-claude"), "output": string(b),
		"log": d.jj(t, "log", "--no-graph", "-T", "description"),
	} {
		if strings.Contains(text, secret) {
			t.Errorf("the check's stdout is in the %s:\n%s", what, text)
		}
	}
	if r := d.recordFile(t, "ritual-claude"); !strings.Contains(r, "state: DONE") || !strings.Contains(r, "summary: 'check passed'") {
		t.Errorf("claude not DONE:\n%s", r)
	}
	if !strings.Contains(string(b), `"due": true`) || !strings.Contains(string(b), `"name": "gcloud"`) {
		t.Errorf("output %s", b)
	}

	// A third run changes nothing, so commits nothing.
	if out3, err := d.rituals(t.Context(), RitualsInput{}); err != nil || out3.Changed {
		t.Errorf("out %+v, err %v", out3, err)
	}
}

// ritualsTool is the rituals tool of d, for the CLI's JSON.
func ritualsTool(d Deps) Tool {
	for _, tl := range All(d) {
		if name, _ := tl.Names(); name == "rituals" {
			return tl
		}
	}
	panic("no rituals tool")
}

func TestRitualsNoneConfigured(t *testing.T) {
	t.Parallel()
	d := newDeps(t, friday, nil, false) // no records, no jj: it must not need either
	out, err := d.rituals(t.Context(), RitualsInput{})
	if err != nil || out.Changed || out.Rituals == nil || len(out.Rituals) != 0 {
		t.Errorf("out %+v, err %v", out, err)
	}
}

func TestRitualCheck(t *testing.T) {
	t.Parallel()
	fails := false
	d := ritualDeps(t, &fails)
	if _, err := d.RitualCheck(t.Context(), "", "nope"); err == nil || !strings.Contains(err.Error(), "gcloud, claude") {
		t.Errorf("err %v", err)
	}
	st, err := d.RitualCheck(t.Context(), fixtureDate, "gcloud")
	if err != nil || !st.Due || st.Name != "gcloud" {
		t.Fatalf("state %+v, err %v", st, err)
	}
	if !d.hasRecord("ritual-gcloud") || d.hasRecord("ritual-claude") {
		t.Errorf("only gcloud was to be checked: gcloud %v, claude %v", d.hasRecord("ritual-gcloud"), d.hasRecord("ritual-claude"))
	}
}

func TestRitualsStartFailure(t *testing.T) {
	t.Parallel()
	d := ritualDeps(t, new(bool))
	d.Ritual = func(context.Context, []string) error {
		return errors.New(`exec: "gcloud": executable file not found in $PATH`)
	}
	out, err := d.rituals(t.Context(), RitualsInput{})
	if err != nil || !out.Rituals[0].Due || !strings.HasPrefix(out.Rituals[0].Why, "check did not start: ") {
		t.Errorf("out %+v, err %v", out, err)
	}
}

func TestRefreshUpdatesRituals(t *testing.T) {
	t.Parallel()
	fails := true
	d := ritualDeps(t, &fails)
	rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR})), Rex: rex.Client{Run: noRun(t)}}
	out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Rituals) != 2 || !out.Rituals[0].Due {
		t.Errorf("rituals %+v", out.Rituals)
	}
	if !d.hasRecord("ritual-gcloud") || !d.hasRecord("ritual-claude") || strings.Contains(d.recordFile(t, "ritual-gcloud"), secret) {
		t.Errorf("refresh did not write the rituals")
	}
	if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.Contains(log, "no evidence of a change; ritual-gcloud due") {
		t.Errorf("commit %q", log)
	}
}
