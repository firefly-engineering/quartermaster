package decision_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

// theKey is what the fake key command prints. No reason and no file may hold it.
const theKey = "SECRET-key-0123456789"

// tokens is the usage reply reports: at a dollar per thousand tokens, a cent.
const tokens = 10

// reply is a 200 with the documented shape of a choice question's answer (create-decision).
func reply(choice string, yes, no float64) http.HandlerFunc {
	return body(fmt.Sprintf(`{"answers":{"decision":{"type":"choice","choice":%q,"confidence":0.5,
		"probabilities":{"no":%v,"yes":%v}}},"usage":{"total_input_tokens":%d,"total_output_tokens":0}}`, choice, no, yes, tokens))
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) }
}

// gemini is a module on a fake Decisions API.
type gemini struct {
	decision.Module
	api      *decision.Gemini
	requests atomic.Int64
}

func newGemini(t *testing.T, h http.HandlerFunc) *gemini {
	t.Helper()
	f := &gemini{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	key := filepath.Join(t.TempDir(), "key")
	if err := exectest.WriteScript(key, `echo "$KEY"`+"\n"); err != nil {
		t.Fatal(err)
	}
	f.api = &decision.Gemini{
		Client: srv.Client(), Endpoint: srv.URL + "/v1beta/decisions", Model: "a-model",
		Key:                 decision.Program{Argv: []string{key}, Env: []string{"KEY=" + theKey}},
		USDPerMillionTokens: 1000, MaxUSDPerMonth: 100,
	}
	f.Module = decision.Module{Backend: f.api, StateFile: statePath(t), Now: noon}
	return f
}

// ask asks d and fails if the key is in the answer or beside the state file.
func (f *gemini) ask(t *testing.T, d decision.Decision, input string) decision.Answer {
	t.Helper()
	a := f.Ask(t.Context(), d, input)
	if strings.Contains(fmt.Sprintf("%+v", a), "SECRET") {
		t.Errorf("the key is in %+v", a)
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(f.StateFile), "*"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err != nil || strings.Contains(string(b), "SECRET") {
			t.Errorf("%s: %v, %s", p, err, b)
		}
	}
	return a
}

// spent is the month's spend in cents, rounded.
func (f *gemini) spent(t *testing.T) int {
	t.Helper()
	u, err := f.Usage()
	if err != nil {
		t.Fatal(err)
	}
	return int(u.SpentUSD*100 + 0.5)
}

// TestGeminiAsks sends the documented request and returns the option with its own probability.
func TestGeminiAsks(t *testing.T) {
	t.Parallel()
	var got map[string]any
	var head http.Header
	var line string
	f := newGemini(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		head, line = r.Header, r.Method+" "+r.URL.String()
		reply("yes", 0.9, 0.1)(w, r)
	})
	a := f.ask(t, worth(), "<the> text")
	if want := (decision.Answer{Option: "yes", Probability: 0.9, Backend: "gemini"}); a != want || !a.OK() {
		t.Errorf("answer %+v, want %+v", a, want)
	}
	if line != "POST /v1beta/decisions" || head.Get("X-Goog-Api-Key") != theKey || head.Get("Content-Type") != "application/json" {
		t.Errorf("%s, headers %v", line, head)
	}
	want := map[string]any{"model": "a-model", "input": "<the> text", "questions": map[string]any{
		"decision": map[string]any{"type": "choice", "instructions": "Is this worth doing?",
			"criteria": map[string]any{"yes": "It is worth doing.", "no": "It is not worth doing."}}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("request %v\nwant %v", got, want)
	}
	if c := f.spent(t); c != 1 {
		t.Errorf("spent %d cents, want the reported tokens' 1", c)
	}
}

// TestThreshold answers at the threshold and not under it.
func TestThreshold(t *testing.T) {
	t.Parallel()
	if a := newGemini(t, reply("no", 0.2, 0.8)).ask(t, worth(), "x"); a.Option != "no" || a.Probability != 0.8 {
		t.Errorf("at the threshold: %+v", a)
	}
	a := newGemini(t, reply("no", 0.21, 0.79)).ask(t, worth(), "x")
	wantNone(t, a, decision.Unsure, `"no" at 0.79`)
	if a.Backend != "gemini" {
		t.Errorf("backend %q", a.Backend)
	}
}

// TestHostileReply refuses every reply that is not exactly an answer to the question, and names
// none of its text.
func TestHostileReply(t *testing.T) {
	t.Parallel()
	const usage = `"usage":{"total_input_tokens":10}`
	answer := func(s string) string { return `{"answers":{"decision":` + s + `},` + usage + `}` }
	for name, s := range map[string]string{
		"empty":              ``,
		"not json":           `SECRET-key-0123456789`,
		"no answers":         `{` + usage + `}`,
		"another question":   `{"answers":{"other":{"type":"choice","choice":"yes","probabilities":{"yes":1,"no":0}}},` + usage + `}`,
		"wrong type":         answer(`{"type":"noul","choice":"yes","probabilities":{"yes":1,"no":0}}`),
		"unknown choice":     answer(`{"type":"choice","choice":"SECRET","probabilities":{"yes":0.9,"no":0.1}}`),
		"unknown option":     answer(`{"type":"choice","choice":"yes","probabilities":{"yes":0.9,"SECRET":0.1}}`),
		"a third option":     answer(`{"type":"choice","choice":"yes","probabilities":{"yes":0.9,"no":0.1,"SECRET":0}}`),
		"no probabilities":   answer(`{"type":"choice","choice":"yes","confidence":0.99}`),
		"a missing one":      answer(`{"type":"choice","choice":"yes","probabilities":{"yes":1}}`),
		"null":               answer(`{"type":"choice","choice":"yes","probabilities":{"yes":1,"no":null}}`),
		"above one":          answer(`{"type":"choice","choice":"yes","probabilities":{"yes":1.01,"no":0}}`),
		"below zero":         answer(`{"type":"choice","choice":"yes","probabilities":{"yes":1,"no":-0.01}}`),
		"not a number":       answer(`{"type":"choice","choice":"yes","probabilities":{"yes":NaN,"no":0}}`),
		"too large a number": answer(`{"type":"choice","choice":"yes","probabilities":{"yes":1e999,"no":0}}`),
		"a string":           answer(`{"type":"choice","choice":"yes","probabilities":{"yes":"SECRET","no":0}}`),
		"both certain":       answer(`{"type":"choice","choice":"yes","probabilities":{"yes":0.95,"no":0.9}}`),
		"not the likeliest":  answer(`{"type":"choice","choice":"no","probabilities":{"yes":0.9,"no":0.1}}`),
		"too long":           answer(`{"type":"choice","choice":"yes","probabilities":{"yes":1,"no":0}}`) + strings.Repeat(" ", 2<<20),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantNone(t, newGemini(t, body(s)).ask(t, worth(), "x"), decision.Failed, "gemini: ")
		})
	}
}

// TestGeminiFails is no answer on every HTTP failure, says no more than the status, sends the
// key nowhere else, and counts nothing for a refusal, which is not billed.
func TestGeminiFails(t *testing.T) {
	t.Parallel()
	var elsewhere atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	for _, status := range []int{302, 307, 400, 401, 429, 500} {
		f := newGemini(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", other.URL+"/"+r.Header.Get("X-Goog-Api-Key"))
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"bad key %s"}}`, r.Header.Get("X-Goog-Api-Key"))
		})
		wantNone(t, f.ask(t, worth(), "x"), decision.Failed, fmt.Sprint("HTTP ", status))
		if c := f.spent(t); status >= 400 && c != 0 || status < 400 && c == 0 {
			t.Errorf("HTTP %d: %d cents counted", status, c)
		}
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("%d redirects followed", n)
	}
	f := newGemini(t, reply("yes", 1, 0))
	f.api.Endpoint = "http://" + theKey + ".invalid:bad/"
	wantNone(t, f.ask(t, worth(), "x"), decision.Failed, "gemini: ")
}

// TestGeminiKeyCommand is no answer when the key command fails, with nothing it wrote in the
// reason, nothing sent and nothing counted.
func TestGeminiKeyCommand(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ body, want string }{
		"fails":     {"echo SECRET; echo SECRET >&2; exit 3\n", "failed"},
		"no key":    {"echo ' '\n", "no key"},
		"two lines": {"echo SECRET; echo SECRET\n", "not one line"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGemini(t, reply("yes", 1, 0))
			if err := exectest.WriteScript(f.api.Key.Argv[0], tc.body); err != nil {
				t.Fatal(err)
			}
			wantNone(t, f.ask(t, worth(), "x"), decision.Failed, tc.want)
			if n, c := f.requests.Load(), f.spent(t); n != 0 || c != 0 {
				t.Errorf("%d requests, %d cents", n, c)
			}
		})
	}
	f := newGemini(t, reply("yes", 1, 0))
	f.api.Key.Argv = []string{"get-key"} // no LookPath
	wantNone(t, f.ask(t, worth(), "x"), decision.Failed, "get-key")
}

// TestMonthlyCap stops calls once the spend reaches the cap, and a new month starts from zero.
func TestMonthlyCap(t *testing.T) {
	t.Parallel()
	now := noon()
	f := newGemini(t, reply("yes", 0.9, 0.1))
	f.Now = func() time.Time { return now }
	f.api.MaxUSDPerMonth = 0.05
	// Small enough a call that what it may cost, about 1.3 thousand tokens, is far under a cent.
	f.api.USDPerMillionTokens = 1
	for range 3 {
		if a := f.ask(t, worth(), "x"); !a.OK() {
			t.Fatalf("under the cap: %+v", a)
		}
	}
	// The API reports a call of 50000 tokens, all of the cap.
	f2 := newGemini(t, body(`{"answers":{"decision":{"type":"choice","choice":"yes","probabilities":{"yes":0.9,"no":0.1}}},"usage":{"total_input_tokens":50000}}`))
	f2.StateFile, f2.Now, f2.api.USDPerMillionTokens, f2.api.MaxUSDPerMonth = f.StateFile, f.Now, 1, 0.05
	if a := f2.ask(t, worth(), "x"); !a.OK() {
		t.Fatalf("under the cap: %+v", a)
	}
	n := f.requests.Load()
	wantNone(t, f.ask(t, worth(), "x"), decision.Capped, "$0.05 cap of 2026-12 is reached")
	if err := os.Remove(f.api.Key.Argv[0]); err != nil { // nor is the key asked for
		t.Fatal(err)
	}
	wantNone(t, f.ask(t, worth(), "x"), decision.Capped, "cap")
	if f.requests.Load() != n {
		t.Error("a call was sent at the cap")
	}
	// A clock behind the file's month, as one in another zone, does not start it over.
	now = time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	wantNone(t, f.ask(t, worth(), "x"), decision.Capped, "2026-12")
	now = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if u, err := f.Usage(); err != nil || u.SpentUSD != 0 || u.Month != "2027-01" {
		t.Errorf("new month: %+v, %v", u, err)
	}
	if a := f2.ask(t, worth(), "x"); !a.OK() {
		t.Errorf("new month: %+v", a)
	}
}

// TestCostAhead refuses a call that may cost more than is left, before it is sent.
func TestCostAhead(t *testing.T) {
	t.Parallel()
	f := newGemini(t, reply("yes", 0.9, 0.1))
	f.api.USDPerMillionTokens, f.api.MaxUSDPerMonth = 1, 0.05
	wantNone(t, f.ask(t, worth(), strings.Repeat("word ", 20000)), decision.Capped, "may cost")
	if n, c := f.requests.Load(), f.spent(t); n != 0 || c != 0 {
		t.Errorf("%d requests, %d cents", n, c)
	}
}

// TestUnknownUsage counts what a call may have cost when its usage never comes back, so calls
// that keep failing reach the cap.
func TestUnknownUsage(t *testing.T) {
	t.Parallel()
	for name, h := range map[string]http.HandlerFunc{
		"malformed": body(`{"answers":`),
		"no usage":  body(`{"answers":{"decision":{"type":"choice","choice":"yes","probabilities":{"yes":0.9,"no":0.1}}}}`),
		"zero":      body(`{"answers":{},"usage":{"total_input_tokens":0}}`),
		"negative":  body(`{"answers":{},"usage":{"total_input_tokens":-5000000}}`),
		"cut off":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The call to cut off ends once its request has arrived, not after a time: a short
			// timeout may pass on a busy machine before anything is sent, which counts nothing.
			var cut context.CancelFunc
			if h == nil {
				h = func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					cut()
					<-r.Context().Done()
				}
			}
			f := newGemini(t, h)
			f.api.MaxUSDPerMonth = 4 // a call may cost about 1.3
			var last decision.Answer
			for range 5 {
				var ctx context.Context
				ctx, cut = context.WithCancel(t.Context())
				last = f.Ask(ctx, worth(), "x")
				cut()
			}
			wantNone(t, last, decision.Capped, "cap")
			if n := f.requests.Load(); n < 2 || n > 3 {
				t.Errorf("%d calls sent under the cap", n)
			}
		})
	}
}

// TestTimeout is no answer, and says so.
func TestTimeout(t *testing.T) {
	t.Parallel()
	f := newGemini(t, func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() })
	f.Timeout = 100 * time.Millisecond
	wantNone(t, f.ask(t, worth(), "x"), decision.Failed, "timed out")
}

// TestCapAcrossCallers holds the cap over modules that share the state file and ask at once.
func TestCapAcrossCallers(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	f := newGemini(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		reply("yes", 0.9, 0.1)(w, r)
	})
	f.api.MaxUSDPerMonth = 4 // three calls of about 1.3 at most until they are answered
	var wg sync.WaitGroup
	var capped atomic.Int64
	for range 10 {
		wg.Go(func() {
			m := f.Module // each its own, as another process has
			if a := m.Ask(t.Context(), worth(), "x"); a.Cause == decision.Capped && capped.Add(1) == 7 {
				close(release)
			}
		})
	}
	wg.Wait()
	if n := f.requests.Load(); n != 3 {
		t.Errorf("%d calls sent, want 3", n)
	}
	if c := f.spent(t); c != 3 {
		t.Errorf("%d cents, want 3", c)
	}
}

// TestBadState is no answer on a state file that cannot be read, which is left as it is.
func TestBadState(t *testing.T) {
	t.Parallel()
	for name, s := range map[string]string{
		"empty":          "",
		"cut":            `{"month":"2026-12","spent_nano`,
		"null":           "null",
		"no spend":       `{"month":"2026-12","day":"2026-12-26","calls":1}`,
		"negative":       `{"month":"2026-12","spent_nano_usd":-1,"day":"2026-12-26","calls":1}`,
		"negative calls": `{"month":"2026-12","spent_nano_usd":1,"day":"2026-12-26","calls":-1}`,
		"no month":       `{"month":"","spent_nano_usd":1,"day":"2026-12-26","calls":1}`,
		"bad day":        `{"month":"2026-12","spent_nano_usd":1,"day":"today","calls":1}`,
		"two values":     `{"month":"2026-12","spent_nano_usd":1,"day":"2026-12-26","calls":1}{}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGemini(t, reply("yes", 0.9, 0.1))
			if err := os.MkdirAll(filepath.Dir(f.StateFile), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.StateFile, []byte(s), 0o644); err != nil {
				t.Fatal(err)
			}
			wantNone(t, f.ask(t, worth(), "x"), decision.Failed, f.StateFile)
			if b, _ := os.ReadFile(f.StateFile); string(b) != s || f.requests.Load() != 0 {
				t.Errorf("file %q, %d requests", b, f.requests.Load())
			}
			if _, err := f.Usage(); err == nil {
				t.Error("Usage read it")
			}
		})
	}
	f := newGemini(t, reply("yes", 0.9, 0.1))
	f.StateFile = ""
	wantNone(t, f.Ask(t.Context(), worth(), "x"), decision.Failed, "state file")
}
