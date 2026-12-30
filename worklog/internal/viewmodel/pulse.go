package viewmodel

import (
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The verdicts of the pulse: what the developer should do now (ADR 0022).
const (
	VerdictAFK    = "AFK ok"
	VerdictQuick  = "quick unblock"
	VerdictDesign = "design session"
)

// Counts is what the records say of the pipeline and of what waits on the developer.
type Counts struct {
	Running  int // agents running: IN_PROGRESS records with a fresh checkout whose phase runs an agent (vocab.AgentRunning)
	Queue    int // the agent queue's depth: TODO issues with a route
	InReview int // records IN_REVIEW
	Quick    int // records waiting on the developer that are not Deep, a PR in review included
	Deep     int // records waiting on the developer that are Deep
	OnYou    int // the rows of *Waiting on you*, which Quick and Deep count too where they ask
}

// Count reads rs once.
func Count(rs []*record.Record) Counts {
	var c Counts
	for _, r := range rs {
		switch {
		case r.AgentRunning():
			c.Running++
		case Queued(r):
			c.Queue++
		case r.State == note.InReview:
			c.InReview++
		}
		if r.WaitsOnDeveloper() {
			c.OnYou++
		}
		if r.State == note.InReview {
			c.Quick++ // a PR waiting on review is the developer's to look at
		} else if Waiting(r) {
			if Deep(r.Tier, r.Phase) {
				c.Deep++
			} else {
				c.Quick++
			}
		}
	}
	return c
}

// Verdict is `design session` when anything is deep, else `quick unblock` when anything is in
// *Waiting on you* or quick
// or the pipeline is empty with its queue blocked (nothing runs though work is queued: the
// pulse is written after the passes, so a queue they could start is not left), else `AFK ok`.
func (c Counts) Verdict() string {
	switch {
	case c.Deep > 0:
		return VerdictDesign
	case c.OnYou > 0, c.Quick > 0, c.Running == 0 && c.Queue > 0:
		return VerdictQuick
	}
	return VerdictAFK
}

// Use is one window of an account's budget.
type Use struct {
	Name    string
	Used    float64   // 0 to 1
	Elapsed float64   // 0 to 1
	Reset   time.Time // zero when unknown
}

// PastMark reports whether u's share used is past its elapsed-time mark. A window with no reset
// time has no elapsed share and is never past the mark. This compares Used directly against
// Elapsed and differs from Budget.Over ("ahead of pace"), where quota.Evaluate allows pace_margin
// and grace (ADR 0020).
func (u Use) PastMark() bool {
	return !u.Reset.IsZero() && u.Used > u.Elapsed
}

// ResetPassed reports whether u's reset time is known and has passed at now, so its Used and
// Elapsed belong to the previous window and no longer describe the current one.
func (u Use) ResetPassed(now time.Time) bool {
	return !u.Reset.IsZero() && !now.Before(u.Reset)
}

// Budget is one account's budget.
type Budget struct {
	Account string
	Pool    string
	Unknown string    // why its usage is unreadable; "" when read
	Over    bool      // ahead of pace
	Failed  string    // why Windows are of a kept reading; "" when just read
	Taken   time.Time // when a kept reading was taken; zero for a live reading
	Windows []Use
}

// Pulse is the pipeline's counts and the accounts' budgets.
type Pulse struct {
	Counts
	Off     bool // the developer has bosun start nothing new
	Cap     int  // [dispatch] max; 0 when none is set
	Budgets []Budget
	At      time.Time
}

// Verdict is the counts', but that a queue nobody works is what the developer asked for when Off.
func (p Pulse) Verdict() string {
	if p.Off {
		p.Queue = 0
	}
	return p.Counts.Verdict()
}
