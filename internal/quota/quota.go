// Package quota reads an account's usage of its agent plan and says whether it is on pace (ADR
// 0020): used no faster than the plan renews, pro-rated to the time left before each window's
// reset. The pace is a pure function ([Evaluate]); [Budget] compares the windows' use against
// their elapsed time for the pulse, [Slack] measures how far a quota's worst window is behind
// pace, and [Resolve] is the pure pick of a model's channel from the quotas' headroom (ADR 0024).
//
// Readings are parsed into windows from `agy usage --json` ([ParseAgy]), from an optional
// per-account `usage_command` ([CommandRunner]) or `token_command` with Claude's usage endpoint
// (usage.go, [TokenRunner]; the token is never kept), and from Claude Code's status line, which
// `worklog quota record` keeps in the worklog's cache directory ([Record], [Load]). A [Meter]
// ties them together for bosun and the worklog to judge accounts with.
//
// The package reads neither the environment nor the cwd: the caller passes the cache directory,
// the clock, the way to run agy or a configured command, and the HTTP client and URL.
package quota

import (
	"fmt"
	"strings"
	"time"
)

// The kinds of harness. Claude and Antigravity are paced (Paced); Omp has no usage reading.
const (
	KindClaude      = "claude"
	KindAntigravity = "antigravity"
	KindOmp         = "omp"
)

// Paced reports whether usage can be read for a harness of kind.
func Paced(kind string) bool { return kind == KindClaude || kind == KindAntigravity }

// The windows a plan renews by, as agy names them.
const (
	Window5h     = "5h"
	WindowWeekly = "weekly"
)

// Length is the length of the window called name, and whether it is one this package knows.
func Length(name string) (time.Duration, bool) {
	switch name {
	case Window5h:
		return 5 * time.Hour, true
	case WindowWeekly:
		return 7 * 24 * time.Hour, true
	}
	return 0, false
}

// DefaultGrace is `[quota] grace` when a config does not set it.
const DefaultGrace = 0.05

// line is the most of w's allowance that may be spent at now and still be on pace: the pro-rated
// share plus margin, and never under grace.
func line(w Window, now time.Time, margin, grace float64) float64 {
	return max(Elapsed(w, now)+margin, grace)
}

// Window is the usage of one renewal window.
type Window struct {
	Name  string        `json:"name"`            // Window5h or WindowWeekly
	Used  float64       `json:"used"`            // the fraction of the allowance spent, 0 to 1
	Reset time.Time     `json:"reset,omitzero"`  // when the window renews; zero when the reading has none
	Len   time.Duration `json:"length,omitzero"` // the window's length
}

// State is whether an account is on pace.
type State int

// The states. Unknown is what usage that cannot be read, or is older than a reset, gives.
const (
	OnPace State = iota
	Over
	Unknown
)

func (s State) String() string {
	return [...]string{"on pace", "ahead of pace", "unknown"}[s]
}

// Verdict is the pace of an account and, for Over and Unknown, why.
type Verdict struct {
	State State
	Why   string
}

// Elapsed is the fraction of w's length gone at now, 0 to 1: 1 for a window with no length.
func Elapsed(w Window, now time.Time) float64 {
	elapsed := 1.0
	if w.Len > 0 {
		elapsed = float64(w.Len-w.Reset.Sub(now)) / float64(w.Len)
	}
	return min(max(elapsed, 0), 1)
}

// Source is where a quota reading came from.
type Source string

// The sources a [Meter] reads usage from.
const (
	SourceAgy          Source = "agy usage"
	SourceTokenCommand Source = "token_command"
	SourceUsageCommand Source = "usage_command"
	SourceKept         Source = "kept reading"
)

// Budget is an account's usage as read, with its pace: what a glance at the dashboard shows
// (Windows) and what holds dispatch back (Verdict).
type Budget struct {
	Verdict
	Windows    []Use         // empty when the usage could not be read
	Source     Source        // where the reading came from; empty when no reading was available
	Age        time.Duration // age of the reading when judged; zero for a live reading
	Taken      time.Time     // when a kept reading was taken; zero for a live reading
	Failed     string        // why the last read failed, when the Verdict is from a kept reading
	Slack      float64       // how far behind pace the worst window is (Slack); meaningless when the Verdict is Unknown
	safeReason string        // failure reason stripped of command output and response bodies, for tick logs
}

// Origin describes where b's reading came from, its age when kept, and any failure reason
// (never holding a token, a command's output, or a response body), on one line.
func (b Budget) Origin() string {
	reason := b.safeReason
	switch b.Source {
	case SourceKept:
		s := fmt.Sprintf("%s (%s old)", b.Source, max(b.Age, 0).Round(time.Second))
		if reason == "" {
			if b.Failed != "" {
				reason = b.Failed
			} else if b.State == Unknown {
				reason = b.Why
			}
		}
		if reason != "" {
			return s + "; " + oneLine(reason)
		}
		return s
	case "":
		if reason == "" {
			reason = b.Why
		}
		if reason != "" {
			return "unknown; " + oneLine(reason)
		}
		return "unknown"
	default:
		return string(b.Source)
	}
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// Headroom is b's slack for Resolve: unknown when the usage could not be read, or is older than a
// reset.
func (b Budget) Headroom() Headroom {
	return Headroom{Slack: b.Slack, Known: b.State != Unknown}
}

// Use is one window's use against its elapsed time at the moment the budget was judged.
type Use struct {
	Name    string
	Used    float64   // the fraction of the allowance spent, 0 to 1
	Elapsed float64   // the fraction of the window gone, 0 to 1
	Reset   time.Time // zero when the reading has none
}

// Uses is windows as Use at now. A window whose reset has passed since taken is of the window
// before: it is left out, as Evaluate does not trust it.
func Uses(windows []Window, taken, now time.Time) []Use {
	var out []Use
	for _, w := range windows {
		if !w.Reset.IsZero() && !now.Before(w.Reset) && taken.Before(w.Reset) {
			continue
		}
		u := Use{Name: w.Name, Used: w.Used, Reset: w.Reset}
		if !w.Reset.IsZero() {
			u.Elapsed = Elapsed(w, now)
		}
		out = append(out, u)
	}
	return out
}

// Evaluate is the pace of windows, read at taken and judged at now: a window is on pace when
// `used <= max((length - (reset - now)) / length + margin, grace)`, with no reset time on pace, and
// a window whose reset has passed since taken unknown, as its reading is of the window before. Any
// window over makes the account Over; else any unknown makes it Unknown.
func Evaluate(windows []Window, taken, now time.Time, margin, grace float64) Verdict {
	var over, unknown []string
	for _, w := range windows {
		if w.Reset.IsZero() {
			continue // unused or just reset
		}
		if !now.Before(w.Reset) && taken.Before(w.Reset) {
			unknown = append(unknown, fmt.Sprintf("%s window reset at %s, after the reading", w.Name, w.Reset.UTC().Format(time.RFC3339)))
			continue
		}
		if w.Used > line(w, now, margin, grace) {
			over = append(over, fmt.Sprintf("%s window %.0f%% used, %.0f%% elapsed, resets %s",
				w.Name, w.Used*100, Elapsed(w, now)*100, w.Reset.UTC().Format(time.RFC3339)))
		}
	}
	switch {
	case len(over) > 0:
		return Verdict{Over, strings.Join(over, "; ")}
	case len(unknown) > 0:
		return Verdict{Unknown, strings.Join(unknown, "; ")}
	}
	return Verdict{State: OnPace}
}
