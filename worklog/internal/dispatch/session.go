package dispatch

import (
	"context"
	"slices"
	"strings"
	"uuid"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// session is the claude session of a fresh dispatch's agent (spec §9.2). The zero session is
// that of a harness of another kind, which has none.
type session struct {
	id, account string
	resume      bool   // id is the record's, to resume; else a new one, to start under
	why         string // why a record that had a worker gets a new session; "" otherwise
}

// newSession is the session of a fresh dispatch of rec on channel on into checkout ws, which
// existed already when reused: the record's, when the same harness, model and account go on in
// the same checkout, which is where claude finds it, else a new one.
func newSession(rec *record.Record, on channel.Resolved, ws string, reused bool) session {
	if on.Harness.Kind != quota.KindClaude {
		return session{}
	}
	s := session{account: on.Harness.AccountName()}
	// The id is typed into a shell: only a uuid, as written here, is.
	_, err := uuid.Parse(rec.Session)
	switch {
	case err != nil:
		s.why = "no session to resume"
	case rec.Harness != on.HarnessName:
		s.why = "the harness changed"
	case rec.Model != on.Model:
		s.why = "the model changed"
	case rec.Account != s.account:
		s.why = "the account changed"
	case rec.WS != ws:
		s.why = "the checkout changed"
	case !reused:
		s.why = "the checkout was recreated"
	default:
		s.id, s.resume = rec.Session, true
		return s
	}
	s.id = uuid.New().String()
	if rec.WS == "" {
		s.why = "" // no fresh worker before this one
	}
	return s
}

// lost is s once its resumed agent did not start: a new session in its place.
func (s session) lost() session {
	return session{id: uuid.New().String(), account: s.account, why: "the session could not be resumed"}
}

// argv is args followed by the flags that start or resume s.
func (s session) argv(args []string) []string {
	switch {
	case s.id == "":
		return args
	case s.resume:
		return append(slices.Clip(args), "--resume", s.id)
	}
	return append(slices.Clip(args), "--session-id", s.id)
}

// summary is what the dispatch writes on the record it claims.
func (s session) summary() string {
	if s.why != "" {
		return "fresh agent: " + s.why
	}
	return freshSummary
}

// followUp is the prompt of a resumed session, which knows the work: the new instruction alone.
func followUp(instruction string) string {
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		return instruction
	}
	return "This work item is dispatched to you again: continue it."
}

// closePane closes the tab of pane, one gone already counting as closed.
func closePane(ctx context.Context, c rex.Client, pane string) error {
	p, err := c.PaneGet(ctx, pane)
	if err == nil {
		err = c.TabClose(ctx, p.Tab)
	}
	if code := rex.Code(err); code == rex.PaneNotFound || code == rex.TabNotFound {
		return nil
	}
	return err
}
