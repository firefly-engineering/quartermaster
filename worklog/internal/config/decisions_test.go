package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	geminiDecisions = "[decisions.gemini]\nmodel = \"g\"\napi_key_command = [\"key\", \"x\"]\nusd_per_million_tokens = 0.1\nmax_usd_per_month = 5\n"
	claudeDecisions = "[decisions.claude]\ncommand = [\"claude\"]\nmodel = \"small\"\nmax_calls_per_day = 20\n"
)

// TestDecisions is off by default, and names no model, price or cap of its own.
func TestDecisions(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cfg, err := Load(Options{Home: home})
	if err != nil || cfg.Decisions != (Decisions{}) {
		t.Errorf("defaults: %+v, %v", cfg.Decisions, err)
	}
	cfg, err = Load(Options{Home: home, Config: write(t, "[decisions]\nbackend = \"gemini\"\ntimeout = \"20s\"\n"+geminiDecisions+claudeDecisions)})
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Decisions
	if d.Backend != "gemini" || time.Duration(d.Timeout) != 20*time.Second {
		t.Errorf("decisions %+v", d)
	}
	if g := d.Gemini; g.Model != "g" || !slices.Equal(g.APIKeyCommand, []string{"key", "x"}) || g.USDPerMillionTokens != 0.1 || g.MaxUSDPerMonth != 5 {
		t.Errorf("gemini %+v", g)
	}
	if c := d.Claude; c.Model != "small" || !slices.Equal(c.Command, []string{"claude"}) || c.MaxCallsPerDay != 20 {
		t.Errorf("claude %+v", c)
	}
	// A table with no backend chosen is kept, and off.
	if cfg, err = Load(Options{Home: home, Config: write(t, claudeDecisions)}); err != nil || cfg.Decisions.Backend != "" {
		t.Errorf("no backend: %+v, %v", cfg.Decisions, err)
	}
}

// TestDecisionsRefused refuses a backend with anything left out: nothing is assumed for a cap, a
// price or a model.
func TestDecisionsRefused(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	without := func(table, key string) string {
		lines := slices.DeleteFunc(strings.SplitAfter(table, "\n"), func(l string) bool { return strings.HasPrefix(l, key) })
		return strings.Join(lines, "")
	}
	set := func(table, key, value string) string { return without(table, key) + key + " = " + value + "\n" }
	for _, c := range []struct{ in, want string }{
		{"[decisions]\nbackend = \"gpt\"\n", "decisions.backend"},
		{"[decisions]\nbackend = \"gemini\"\n", "[decisions.gemini]"},
		{"[decisions]\nbackend = \"claude\"\n" + geminiDecisions, "[decisions.claude]"},
		{"[decisions]\ntimeout = \"0s\"\n", "positive"},
		{"[decisions]\nthreshold = 1\n", "unknown key"},
		{without(geminiDecisions, "model"), "decisions.gemini.model"},
		{without(geminiDecisions, "api_key_command"), "decisions.gemini.api_key_command"},
		{set(geminiDecisions, "api_key_command", `[""]`), "decisions.gemini.api_key_command"},
		{without(geminiDecisions, "usd_per_million_tokens"), "decisions.gemini.usd_per_million_tokens"},
		{set(geminiDecisions, "usd_per_million_tokens", "0"), "decisions.gemini.usd_per_million_tokens"},
		{without(geminiDecisions, "max_usd_per_month"), "decisions.gemini.max_usd_per_month"},
		{set(geminiDecisions, "max_usd_per_month", "-1.0"), "decisions.gemini.max_usd_per_month"},
		{set(geminiDecisions, "max_usd_per_month", "inf"), "decisions.gemini.max_usd_per_month"},
		{set(geminiDecisions, "max_usd_per_month", "nan"), "decisions.gemini.max_usd_per_month"},
		{without(claudeDecisions, "command"), "decisions.claude.command"},
		{without(claudeDecisions, "model"), "decisions.claude.model"},
		{without(claudeDecisions, "max_calls_per_day"), "decisions.claude.max_calls_per_day"},
		{set(claudeDecisions, "max_calls_per_day", "-1"), "decisions.claude.max_calls_per_day"},
	} {
		if _, err := Load(Options{Home: home, Config: write(t, c.in)}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.in, err, c.want)
		}
	}
}

// TestDecisionThresholds: each decision is asked only once its own threshold is set, a
// probability above 0 and at most 1.
func TestDecisionThresholds(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	load := func(in string) (Decisions, error) {
		cfg, err := Load(Options{Home: home, Config: write(t, in)})
		return cfg.Decisions, err
	}
	d, err := load("[decisions]\nbackend = \"claude\"\n" + claudeDecisions)
	if err != nil || d.WorthReworking != nil || d.NothingNew != nil {
		t.Errorf("a backend alone: %+v, %v", d, err)
	}
	d, err = load("[decisions]\nworth_reworking = 0.8\nnothing_new = 1.0\n")
	if err != nil || d.WorthReworking == nil || *d.WorthReworking != 0.8 || d.NothingNew == nil || *d.NothingNew != 1 {
		t.Errorf("set: %+v, %v", d, err)
	}
	for in, want := range map[string]string{
		"worth_rework = 0.8":     "unknown key",
		"worth_reworking = 0.0":  "decisions.worth_reworking",
		"worth_reworking = -0.1": "decisions.worth_reworking",
		"nothing_new = 1.01":     "decisions.nothing_new",
		"nothing_new = nan":      "decisions.nothing_new",
	} {
		if _, err := load("[decisions]\n" + in + "\n"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}
