package tick

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/quota"
)

const (
	claudeOnly   = `{"rituals":[],"models":[{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"}}}`
	claudeAndAgy = `{"rituals":[],"models":[{"name":"gem","channels":[{"harness":"agy","quota":{"account":"antigravity","pool":"Gemini Models"}},{"harness":"agy","quota":{"account":"antigravity","pool":"Claude and GPT models"}}]},{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"},"agy":{"kind":"antigravity","account":"antigravity"}}}`
	meTOML       = "[github]\nbudget_floor = 0\n[dispatch]\nmax = 4\n[projects.\"me/app\".dispatch]\nmax = 2\n"
)

// reset is when the 5h windows of these tests end: half of one has elapsed at the fixture's now.
func (f *fixture) reset() time.Time { return f.now.Add(150 * time.Minute) }

// kept keeps a reading of account taken age ago, percent used, whose window ends at reset.
func (f *fixture) kept(account string, percent int, age time.Duration, reset time.Time) {
	f.t.Helper()
	if err := quota.Record(f.clients.Meter.Dir, account, statusLine(percent, reset), f.now.Add(-age)); err != nil {
		f.t.Fatal(err)
	}
}

func statusLine(percent int, reset time.Time) []byte {
	return fmt.Appendf(nil, `{"rate_limits":{"five_hour":{"used_percentage":%d,"resets_at":%d}},"extra":"CMD_OUT_MARKER"}`, percent, reset.Unix())
}

// claude reads the claude account from source, as answering out or err, and counts its runs.
func (f *fixture) claude(source quota.Source, out []byte, err error) *int {
	runs := new(int)
	f.clients.Meter.Claude = map[string]quota.Runner{"claude": {Source: source, Run: func(context.Context) ([]byte, error) {
		*runs++
		return out, err
	}}}
	return runs
}

// agy makes `agy usage --json` answer the pools at the fraction remaining, reset at the time given.
func (f *fixture) agy(reset string, remaining float64, pools ...string) {
	groups := make([]string, len(pools))
	for i, p := range pools {
		groups[i] = fmt.Sprintf(`{"name":%q,"buckets":[{"window":"5h","remaining_fraction":%g,"reset_time":%q}]}`, p, remaining, reset)
	}
	out := `{"command":{"name":"usage","data":{"groups":[` + strings.Join(groups, ",") + `]}},"extra":"AGY_OUT_MARKER"}`
	f.clients.Meter.Agy = func(context.Context) ([]byte, error) { return []byte(out), nil }
}

// me is a tick that dispatches for me/app, which has no ready issue, with the worklog's models.
func me(t *testing.T, toml, models string) *fixture {
	t.Helper()
	f := setup(t, toml)
	f.issues("me/app", `[]`)
	f.repo("me/app", `[]`)
	f.wl.on("rituals ", models)
	return f
}

// TestTickPacesQuota holds the picks of a tier whose one channel draws on an antigravity pool ahead
// of pace, and writes its event; a pool on pace dispatches (ADR 0024).
func TestTickPacesQuota(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		remaining float64
		dispatch  bool
	}{{"ahead of pace", 0.2, false}, {"on pace", 0.8, true}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, webTOML(t))
			f.web()
			f.wl.on("rituals ", `{"rituals":[],"models":[{"name":"m","channels":[{"harness":"agy","quota":{"account":"antigravity","pool":"Gemini Models"}}]}],"tier_minimum":{"default":"m"},"harnesses":{"agy":{"kind":"antigravity","account":"antigravity"}}}`)
			f.agy(f.reset().Format(time.RFC3339), tt.remaining, "Gemini Models")
			f.mustRun()
			if got := f.calls.index("worklog dispatch ") >= 0; got != tt.dispatch {
				t.Errorf("dispatched = %v, want %v:\n%s", got, tt.dispatch, f.calls)
			}
			// The event is written only when the account is ahead of pace.
			if got := strings.Contains(f.calls.String(), "bosun-quota-antigravity"); got == tt.dispatch {
				t.Errorf("event written = %v, dispatched %v:\n%s", got, tt.dispatch, f.calls)
			}
		})
	}
}

// The last step of a tick tells the worklog the cap and each configured account's budget, once,
// after the passes.
func TestTickWritesThePulse(t *testing.T) {
	t.Parallel()
	f := setup(t, webTOML(t))
	f.issues("o/web", `[]`)
	f.wl.on("rituals ", `{"rituals":[],"models":[{"name":"m","channels":[{"harness":"agy","quota":{"account":"gem","pool":"Gemini Models"}},{"harness":"claude","quota":{"account":"work"}}]}],"tier_minimum":{"default":"m"},"harnesses":{"agy":{"kind":"antigravity","account":"gem"},"claude":{"kind":"claude","account":"work"}}}`)
	f.agy(f.reset().Format(time.RFC3339), 0.75, "Gemini Models")
	f.mustRun()
	const want = `worklog pulse {"cap":4,"budgets":[` +
		`{"account":"gem","pool":"Gemini Models","windows":[{"name":"5h","used":0.25,"elapsed":0.5,"reset":"2026-12-19T14:30:00Z"}]},` +
		`{"account":"work","unknown":"no reading kept: pipe the status line into ` + "`worklog quota record --account work`" + `"}]}`
	all := f.calls.all()
	if last := all[len(all)-1]; last != want {
		t.Errorf("the tick's last worklog call:\n%s\nwant:\n%s", last, want)
	}
	if n := len(f.calls.starting("worklog pulse ")); n != 1 {
		t.Errorf("%d pulse calls, want 1:\n%s", n, f.calls)
	}
}

// TestTickPerimeterFromWorklog: a tick takes each project's perimeter (including `<owner>/*`
// wildcards and `default_accounts`) from the worklog and holds a fenced project when its own
// account is over pace even though an outside account is on pace.
func TestTickPerimeterFromWorklog(t *testing.T) {
	t.Parallel()
	f := setup(t, meTOML+"[projects.\"work/app\".dispatch]\nmax = 2\n")
	f.kept("claude", 10, 0, f.reset()) // on pace
	f.kept("work", 90, 0, f.reset())   // reserved, ahead of pace
	f.issues("work/app", `[{"number":1,"title":"Work task","url":"https://github.com/work/app/issues/1","state":"OPEN","labels":[{"name":"ready-for-agent"}]}]`)
	f.issues("me/app", `[{"number":2,"title":"Personal task","url":"https://github.com/me/app/issues/2","state":"OPEN","labels":[{"name":"ready-for-agent"}]}]`)
	f.wl.on("projects ", `{"default_accounts":["claude"],"projects":[{"repo":"work/*","accounts":["work"]}]}`)
	f.wl.on("rituals ", `{"rituals":[],"models":[{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}},{"harness":"claude-work","quota":{"account":"work"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"},"claude-work":{"kind":"claude","account":"work"}}}`)
	f.wl.on("item ", `{"record":{"id":"app-2","state":"TODO","kind":"issue","repo":"me/app","ref":"me/app#2"}}`)
	wantOutput(t, f.mustRun(), "work/app#1: held back:", "dispatched ^app-2 in me/app")
}

// TestTickReadsUsageOnce: an account with no kept reading is read by its command, once a tick
// though the dispatch pass and the pulse both judge it, and the pulse carries the reading.
func TestTickReadsUsageOnce(t *testing.T) {
	t.Parallel()
	for _, source := range []quota.Source{quota.SourceUsageCommand, quota.SourceTokenCommand} {
		t.Run(string(source), func(t *testing.T) {
			t.Parallel()
			f := me(t, meTOML, claudeOnly)
			f.issues("me/app", `[{"number":2,"title":"Task","url":"https://github.com/me/app/issues/2","state":"OPEN","labels":[{"name":"ready-for-agent"}]}]`)
			runs := f.claude(source, statusLine(25, f.reset()), nil)
			f.mustRun()
			if *runs != 1 {
				t.Errorf("%d runs, want 1", *runs)
			}
			f.calls.want(t, `{"account":"claude","windows":[{"name":"5h","used":0.25,"elapsed":0.5,"reset":"2026-12-19T14:30:00Z"}]}`)
		})
	}
}

// TestTickPulseCarriesKeptTaken: when a kept reading stands in (no command or a failed one), the
// pulse carries when it was taken so `worklog dash` can show its age.
func TestTickPulseCarriesKeptTaken(t *testing.T) {
	t.Parallel()
	f := me(t, mergeTOML("me/app"), claudeOnly)
	f.kept("claude", 25, 5*time.Minute, f.reset())
	f.mustRun()
	f.calls.want(t, `{"account":"claude","taken":"2026-12-19T11:55:00Z","windows":[{"name":"5h","used":0.25,"elapsed":0.5,"reset":"2026-12-19T14:30:00Z"}]}`)
}

// TestQuotaLogReusesLiveReading: a second Budget call for the same account+pool later in the same
// tick returns the live reading already taken (Source live, Age 0, Taken zero) rather than a
// sub-minute kept-reading cache hit, while keeping distinct pools separate.
func TestQuotaLogReusesLiveReading(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	reset := now.Add(150 * time.Minute)
	var runs int
	m := quota.Meter{
		Dir: t.TempDir(),
		Now: func() time.Time { return now },
		Claude: map[string]quota.Runner{
			"claude": {
				Source: quota.SourceUsageCommand,
				Run: func(context.Context) ([]byte, error) {
					runs++
					return statusLine(25, reset), nil
				},
			},
		},
		Agy: func(context.Context) ([]byte, error) {
			return []byte(`{"command":{"name":"usage","data":{"groups":[` +
				`{"name":"Gemini Models","buckets":[{"window":"5h","remaining_fraction":0.8,"reset_time":"` + reset.Format(time.RFC3339) + `"}]},` +
				`{"name":"Claude and GPT models","buckets":[{"window":"5h","remaining_fraction":0.3,"reset_time":"` + reset.Format(time.RFC3339) + `"}]}` +
				`]}}}`), nil
		},
	}
	ql := newQuotaLog(m)
	claudeAcct := quota.Account{Name: "claude", Kind: quota.KindClaude}
	first := ql.Budget(t.Context(), claudeAcct)
	now = now.Add(10 * time.Second)
	second := ql.Budget(t.Context(), claudeAcct)
	if runs != 1 {
		t.Errorf("command ran %d times, want 1", runs)
	}
	if second.Source != quota.SourceUsageCommand || !second.Taken.IsZero() || second.Age != 0 {
		t.Errorf("second call = {Source:%q Taken:%v Age:%v}, want live reading with zero Taken and Age",
			second.Source, second.Taken, second.Age)
	}
	if first.Source != second.Source || len(second.Windows) != 1 {
		t.Errorf("first=%+v second=%+v", first, second)
	}
	// Distinct antigravity pools of the same account remain separate.
	gem := ql.Budget(t.Context(), quota.Account{Name: "antigravity", Kind: quota.KindAntigravity, Pool: "Gemini Models"})
	cg := ql.Budget(t.Context(), quota.Account{Name: "antigravity", Kind: quota.KindAntigravity, Pool: "Claude and GPT models"})
	if len(gem.Windows) != 1 || len(cg.Windows) != 1 || gem.Windows[0].Used == cg.Windows[0].Used {
		t.Errorf("pools collided: gem=%+v cg=%+v", gem.Windows, cg.Windows)
	}
}

func TestTickUsageCommandNonClaudeRefused(t *testing.T) {
	t.Parallel()
	f := setup(t, meTOML+"[account.gem]\nusage_command = [\"fetch\"]\n")
	f.wl.on("projects ", `{"default_accounts":["gem"],"account_kinds":{"gem":"antigravity"},"projects":[]}`)
	_, err := f.run()
	wantError(t, err, "usage_command", "antigravity")
}

// TestTickQuotaOutput: a full tick prints where each judged account's reading came from, once an
// account, and never what a command wrote.
func TestTickQuotaOutput(t *testing.T) {
	t.Parallel()
	pools := []string{"Gemini Models", "Claude and GPT models"}
	exit := &command.ExitError{Args: []string{"usage"}, Stdout: []byte("CMD_STDOUT_MARKER"), Stderr: []byte("CMD_STDERR_MARKER")}
	http401 := errors.New("token_command claude-token: usage endpoint answered HTTP 401")
	for _, tt := range []struct {
		name   string
		toml   string // instead of meTOML
		models string
		setup  func(f *fixture)
		want   []string
	}{
		{name: "a token_command that reads", models: claudeOnly,
			setup: func(f *fixture) { f.claude(quota.SourceTokenCommand, statusLine(25, f.reset()), nil) },
			want:  []string{"claude: token_command"}},
		{name: "a failing command, a kept reading standing in", models: claudeOnly,
			setup: func(f *fixture) {
				f.claude(quota.SourceTokenCommand, nil, http401)
				f.kept("claude", 20, 5*time.Minute, f.reset())
			},
			want: []string{"claude: kept reading (5m0s old); reading usage failed: token_command claude-token: usage endpoint answered HTTP 401"}},
		{name: "a failing command, a stale kept reading", models: claudeOnly,
			setup: func(f *fixture) {
				f.claude(quota.SourceTokenCommand, nil, http401)
				f.kept("claude", 20, time.Hour, f.now.Add(-time.Minute))
			},
			want: []string{"claude: kept reading (1h0m0s old); 5h window reset at 2026-12-19T11:59:00Z, after the reading; reading usage failed: token_command claude-token: usage endpoint answered HTTP 401"}},
		{name: "a failing command, no kept reading", models: claudeOnly,
			setup: func(f *fixture) { f.claude(quota.SourceTokenCommand, nil, http401) },
			want:  []string{"claude: unknown; reading usage failed: token_command claude-token: usage endpoint answered HTTP 401; no reading kept"}},
		{name: "failing usage_command and agy", models: claudeAndAgy,
			setup: func(f *fixture) {
				f.claude(quota.SourceUsageCommand, nil, exit)
				f.clients.Meter.Agy = func(context.Context) ([]byte, error) { return nil, exit }
				f.kept("claude", 20, 7*time.Minute, f.reset())
			},
			want: []string{"antigravity: unknown; agy usage failed: exited non-zero",
				"claude: kept reading (7m0s old); reading usage failed: exited non-zero"}},
		{name: "malformed agy usage", models: claudeAndAgy,
			setup: func(f *fixture) { f.agy("AGY_JSON_MARKER", 0.8, pools...) },
			want: []string{"antigravity: unknown; agy usage: output could not be parsed",
				"claude: unknown; no reading kept: pipe the status line into `worklog quota record --account claude`"}},
		{name: "a kept reading under a minute old", models: claudeOnly,
			setup: func(f *fixture) {
				f.claude(quota.SourceTokenCommand, nil, errors.New("must not run"))
				f.kept("claude", 20, 20*time.Second, f.reset())
			},
			want: []string{"claude: kept reading (20s old)"}},
		{name: "usage_command and two agy pools", models: claudeAndAgy,
			setup: func(f *fixture) {
				f.claude(quota.SourceUsageCommand, statusLine(25, f.reset()), nil)
				f.agy(f.reset().Format(time.RFC3339), 0.8, pools...)
			},
			want: []string{"antigravity: agy usage", "claude: usage_command"}},
		{name: "an auto-merge-only tick, judged by the pulse", toml: mergeTOML("me/app"), models: claudeOnly,
			setup: func(f *fixture) { f.kept("claude", 20, 3*time.Minute, f.reset()) },
			want:  []string{"claude: kept reading (3m0s old)"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			toml := tt.toml
			if toml == "" {
				toml = meTOML
			}
			f := me(t, toml, tt.models)
			tt.setup(f)
			out := f.mustRun()
			if strings.Contains(out, "_OUT_MARKER") {
				t.Errorf("the output has what a command wrote:\n%s", out)
			}
			var got []string
			for line := range strings.Lines(out) {
				if l, ok := strings.CutPrefix(line, "bosun: quota "); ok {
					got = append(got, strings.TrimSuffix(l, "\n"))
					if strings.Contains(l, "_MARKER") {
						t.Errorf("the line has what a command wrote: %q", l)
					}
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("quota lines =\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}
}
