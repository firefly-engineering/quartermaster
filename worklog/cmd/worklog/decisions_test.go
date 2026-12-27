package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// decisionsHost is a host whose config file is body, and the function that runs `worklog
// decisions` on it.
func decisionsHost(t *testing.T, body string) (host, func() (int, string, string)) {
	t.Helper()
	h := testHost(t)
	h.tmp = t.TempDir()
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return h, func() (int, string, string) {
		var out, errb bytes.Buffer
		code := run([]string{"decisions"}, &out, &errb, h)
		return code, out.String(), errb.String()
	}
}

// TestDecisionsOff prints zero counts and no cap with nothing configured, and writes no file.
func TestDecisionsOff(t *testing.T) {
	t.Parallel()
	h, decisions := decisionsHost(t, "")
	code, out, errs := decisions()
	const want = "backend: none, every decision takes the code's default\n" +
		"gemini: $0 spent in 2026-10, no cap configured\n" +
		"claude: 0 calls on 2026-10-19, no cap configured\n"
	if code != 0 || out != want || errs != "" {
		t.Errorf("code %d, stdout %q, stderr %q", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(h.home, ".local")); err == nil {
		t.Error("wrote state")
	}
	var usage bytes.Buffer
	if code := run([]string{"decisions", "extra"}, io.Discard, &usage, h); code != 2 {
		t.Errorf("extra argument: code %d", code)
	}
}

// TestDecisionsCounts asks each backend as main wires it, and prints what was counted.
func TestDecisionsCounts(t *testing.T) {
	t.Parallel()
	const answer = `{"choice":"yes","probabilities":{"yes":0.9,"no":0.1}}`
	h, decisions := decisionsHost(t, `[decisions]
backend = "claude"
[decisions.gemini]
model = "g"
api_key_command = ["key"]
usd_per_million_tokens = 2.0
max_usd_per_month = 5.0
[decisions.claude]
command = ["claude"]
model = "small"
max_calls_per_day = 20
`)
	bin := t.TempDir()
	for name, body := range map[string]string{
		"claude": `echo '{"type":"result","subtype":"success","is_error":false,"structured_output":` + answer + "}'\n",
		"key":    "echo k\n",
	} {
		if err := exectest.WriteScript(filepath.Join(bin, name), body); err != nil {
			t.Fatal(err)
		}
	}
	h.lookPath = func(name string) (string, error) { return filepath.Join(bin, name), nil }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"answers":{"decision":{"type":"choice",`+answer[1:]+`},"usage":{"total_input_tokens":1500}}`)
	}))
	t.Cleanup(srv.Close)
	h.decisionsURL = srv.URL

	cfg, err := config.Load(config.Options{Home: h.home, DefaultPath: defaultConfigPath(h.getenv, h.home)})
	if err != nil {
		t.Fatal(err)
	}
	d := decision.Decision{Name: "d", Question: "q?", Threshold: 0.5,
		Options: []decision.Option{{ID: "yes", Description: "y"}, {ID: "no", Description: "n"}}}
	for _, backend := range []string{decision.ClaudeName, decision.GeminiName} {
		cfg.Decisions.Backend = backend
		if a := decisionModule(cfg, h).Ask(t.Context(), d, "text"); a.Option != "yes" || a.Backend != backend {
			t.Errorf("%s: %+v", backend, a)
		}
	}
	code, out, errs := decisions()
	const want = "backend: claude\n" +
		"gemini: $0.003 of $5 spent in 2026-10\n" +
		"claude: 1 of 20 calls on 2026-10-19\n"
	if code != 0 || out != want || errs != "" {
		t.Errorf("code %d, stdout %q, stderr %q", code, out, errs)
	}

	state := filepath.Join(h.home, ".local", "state", "quartermaster", "worklog", "decisions.json")
	if err := os.WriteFile(state, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := decisions(); code != 1 || out != "" || errs == "" {
		t.Errorf("a corrupt file: code %d, stdout %q, stderr %q", code, out, errs)
	}
}

// TestDepsHaveTheDecisionModule: what every verb, and serve, is built from asks the backend
// configured, and none by default.
func TestDepsHaveTheDecisionModule(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	cfg := config.Config{}
	if d := deps(cfg, config.Flags{}, h).Decisions; d.Backend != nil {
		t.Errorf("by default: %+v", d)
	}
	cfg.Decisions = config.Decisions{Backend: decision.ClaudeName, Claude: &config.ClaudeDecisions{Command: []string{"claude"}, Model: "small", MaxCallsPerDay: 1}}
	if d := deps(cfg, config.Flags{}, h).Decisions; d.Backend == nil || d.Backend.Name() != decision.ClaudeName || d.StateFile == "" {
		t.Errorf("configured: %+v", d)
	}
}
